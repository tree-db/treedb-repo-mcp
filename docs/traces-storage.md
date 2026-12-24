# LLM Traces & Agent Observability (`traces-db`)

`treedb-repo-mcp` persists LLM and agent observability spans in a dedicated TreeDB database (`traces-db`) isolated from `control-db` and mounted repository databases — delivering OTLP/HTTP ingestion, columnar analytical rollups, opt-in `text_v2` BM25 prompt/error search, a Trace Explorer waterfall UI, and self-diagnosis MCP tools in **one static Go binary** (zero ClickHouse/Postgres/Redis cluster required).

## Configuration & Endpoints

### Daemon OTLP/HTTP Receiver

In multi-repo daemon mode (`repos.toml` / `repos.json`):

```toml
# Optional: defaults to sibling "traces-db" next to control_db_dir (or repos.toml)
traces_db_dir = "/path/to/traces-db"

# Optional: set true (or pass --disable-traces-db to `treedb-repo-mcp daemon`) to disable traces-db
disable_traces_db = false
```

Enable the opt-in OTLP/HTTP receiver on `--http` via `--otlp-http` (or `TREEDB_OTLP_HTTP=1`):

```bash
treedb-repo-mcp daemon --config ~/.config/treedb-mcp/repos.toml --http 127.0.0.1:7337 \
  --otlp-http \
  --otlp-queue-size 4096 \
  --traces-raw-ttl 14d \
  --traces-meta-ttl 90d
```

- **Ingest endpoints:** `POST /v1/traces` and `POST /v1/logs` (`application/json` and `application/x-protobuf`, optional `Content-Encoding: gzip`, 16 MiB decompressed cap); `POST /v1/metrics` returns deterministic `200 OK` `{}`.
- **Query & Dashboard APIs:** `GET /api/traces` (add `include_internal=0` to leave out client traces with no model, tokens, errors, chat or tool call), `GET /api/traces/{trace_id}` (add `payloads=0` to leave out payload text, and `view=turns` to group a flat Claude Code session by prompt), `GET /api/traces/{trace_id}/spans/{span_id}`, `GET /api/traces/rollups?window=1h|24h|7d|30d`, `GET /api/traces/timeseries?window=7d&step=hour|day` (see [Hourly totals](#hourly-totals-trace_totals)), `GET /api/issues` and `GET|POST /api/issues/{fingerprint}` (see [Errors as issues](#errors-as-issues-trace_issues); plus `/dashboard` Trace Explorer waterfall and Active Agents UX).
- **Traces of an agent:** `agent_id` on `GET /api/traces` and `GET /api/traces/rollups` matches the agent that a span names, and every span of the session that this agent registered with `register_turn`. Most clients do not record the registered name, so their traces are found by the session. A caller that may not see the agent gets only the spans that name it.
- **Derived project on ingest:** when a span arrives with an empty `repo` and a non-empty `session_id`, `WriteSpans` looks up the project currently registered for that session and stores it as `repo` with `repo_derived: true`. Spans that already carry `repo` keep it (`repo_derived: false`). If a session moves to another project, new spans get the new project while previously stored spans keep theirs. Unregistered sessions stay empty, and spans with a `tenant_id` or `acl_groups` (or on an engine-RLS store) never derive `repo` from un-tenanted coordination records.
- **Older traces:** if there are more, the answer has `older_until`. Send it as `until`, and `older_after`, if present, as `after`. This also goes on when the scan limit was reached before the page was full. A trace with older spans can come back there with only those; leave out the ones already listed. If more than 20,000 spans start in the same nanosecond, some traces can be missing. `offset` stays within what one scan reads. A text search has its own values in `search`.
- **Finding an ID:** `GET /api/traces/find?id=<text>` says whether a text is a trace, a session or an agent: `found`, `field` (`trace_id`, `session_id` or `agent_id`) and `value`. The first 8 or more characters of a trace or session ID are enough if only one ID starts with them. A caller finds only IDs of traces it may read.
- **Runs:** `GET /api/runs` lists client sessions, one row each. It joins agents, traces and MCP calls by session ID, ignoring letter case, and never by agent name, repo, host or time.
  - Without a usable session ID, an agent, a trace or an MCP transport session is a run of its own. A placeholder such as `default` is not a session ID. Spans without one belong to the session of their trace if it has exactly one. Client internals are left out, and `unlisted_mcp_calls` counts the calls that name no session at all.
  - `last_activity_at` is the newest model or tool event. Heartbeats and registered turns only change `last_seen_at`. A run is `quiet` when its agent is working and its last event is more than 10 minutes old. Without a full read of the last 10 minutes, no run is called quiet.
  - Parameters: `window=1h|24h|7d|30d` or `since` and `until`, `repo`, `client`, `model`, `agent`, `status` (the state of the agent, `none` without one, or `registered` for any), `q`, `limit` and `offset`. For later pages, send the returned `until`.
  - `registered_at` is when an agent was first seen in the session. `last_error_at` is the time of the newest error, with its `last_error_type`, or with `last_error_tool` if an MCP call failed.
  - `sources` says for each source whether it was read in full, and otherwise from when (`complete_since`). At most 25,000 spans and 25,000 calls are read. When one of the limits is hit, `total_partial` is true, and costs and errors can be too low.
  - A caller limited by tenant or access groups sees traces only. A caller limited to repos sees only rows of those repos. Neither that caller nor one with redacted payloads gets titles.
  - **Links:** `links` holds the pull requests of a run. A link is `certain` if a registered turn of the session names the repo and a branch that is not a default one (`main`, `master`, `trunk`, `develop`, `HEAD`), and exactly one pull request of that repo has the branch as its head, was open between the start of the run and 7 days after its end, and was not merged or closed before the run started. A run without a registered turn has no link, so no link does not mean that there is no pull request.
    - Other links have a `reason`: `several_pull_requests` fit the branch, `task_ref_only` (only the task names it), `close_time_not_known` (GitHub's closing time is not stored, so it may have been closed before the run), or `not_all_read`. No number counts them. Agent names, titles and times alone never make a link.
    - `state` is `open`, `closed`, `merged`, or `reverted` when a later merged pull request of the repo says `Reverts #N` or `Reverts owner/repo#N`. A revert that was itself reverted does not count. `findings` comes from the newest completed auto review, and `findings_outdated` says that it was for an older commit. CI results are not known.
  - **Ratings:** `POST /api/runs/rating` with `key`, `since`, `until`, `rating` (`good` or `bad`), `labels` and `note` replaces the rating of a run in that list. Without a rating, labels and a note it removes it. The limits are 10 labels of 40 characters and a note of 2,000 characters. Text that looks like a secret is refused. Ratings are stored in the control database by run key, and stay when the traces are pruned.
    - A caller who gets no titles gets no labels or notes either (`note_hidden`), and cannot send any. What that caller saves changes only good or bad.
  - **Outcome:** `outcome` covers all runs that match the filters, not only the page. The success rate is `good` / `rated`. The cost per merged pull request is `merged_cost_usd` / `merged_prs`: the cost, within the period, of all runs with a certain link to a merged pull request. A pull request with several runs counts once. `partial` means that this number can be wrong: a run has no known cost, a source could not be read in full, or a limit was hit (5,000 turns, 2,000 pull requests of a repo, 5,000 in all). `repos_without_prs` counts repos that runs worked in but that have no GitHub data here.
  - A caller limited by tenant or access groups gets no links. A caller limited to repos gets only links to those repos.
- **Fleet capture:**
  - **AGY tailer:** `treedb-repo-mcp trace-tail --brain-dir ~/.gemini/antigravity-cli/brain --endpoint http://127.0.0.1:7337` (incremental byte-offset + inode/mtime cursor, client-side secret redaction, presence heartbeats).
  - **Claude Code & Codex CLI:** `treedb-repo-mcp setup --client claude,codex --url http://127.0.0.1:7337/mcp --emit-otlp` (supports `--dry-run`, atomic fail-closed config merges).
- **MCP self-diagnosis tools:** `search_traces` (compact summaries, no raw payloads) and `get_trace` (cycle-safe nested span tree, `include_payloads=false` by default).

## Storage Architecture: `template-v1` + `typed_column_part` + Opt-In `text_v2` BM25

- **Primary collection (`spans`):** Row-primary `DocumentFormatTemplateV1` with native TreeDB secondary indexes on `trace_id`, `session_id`, `agent_id`, `repo`, `model`, `tool_name`, `status`, `start_ns`, `start_ns_desc`, and `tenant_id`.
- **Native columnar rollups (`typed_column_part`):** Enabled by default (`TraceStoreOptions.DisableColumnar: false`, backed by `ProfileCommandWALDurable`) across 18 non-nullable rollup columns (`trace_id`, `span_id`, `session_id`, `agent_id`, `client`, `repo`, `model`, `status`, `error_type`, `tenant_id`, `start_ns`, `duration_ms`, `input_tokens`, `output_tokens`, `reasoning_tokens`, `cache_read_tokens`, `cache_create_tokens`, `cost_usd`). `ComputeRollups` executes via `gomap`'s native `ScanProjectedColumnsParallel` with zone-map predicates and exposes honest per-metric execution path stats (`columnar_agg_used`, `doc_fetches`, `execution_path`, `metric_paths`):
  - `totals_and_tokens`, `cost_usd`: `typed_column_part` (`0` primary doc fetches)
  - `latency_quantiles` (`p50`/`p95`): `typed_column_part_scan` (projected `duration_ms` column scan + exact percentile over spans with `duration_ms > 0`; `latency_samples` is their count, and the percentiles are `0` when it is `0`)
  - `top_errors`: `typed_column_part` (when 0 errors or `Scope.RedactPayloads=true`, both with 0 doc fetches) or `typed_column_part+error_doc_fetch` (reads one document per matching error span, because messages are not in the columns, plus one more per returned encrypted group: at most the scan cap plus 10)
- **Error grouping (`top_errors`):** Both paths use the same grouping, newest span first. Plain errors group by normalized message (lower case, single spaces, placeholders for UUIDs, hex IDs and numbers, at most 200 bytes) and list their `error_types`. Errors with no message, encrypted errors, and all errors under `Scope.RedactPayloads=true` group by `error_type` alone; encrypted and plain errors never share a group, and no key or `fingerprint` is derived from encrypted or redacted text. The first 1,000 distinct groups are counted, the 10 largest are returned, and spans in any further group are reported in a last group with `error_type` and `fingerprint` set to `other`. `sample_message` is clipped to 4 KiB and then ends in `…`; the group key still comes from the full message. Samples therefore hold at most about 4 MiB per request. No ciphertext is held while grouping: for each returned encrypted group, the newest document is read again and its message decrypted and clipped. If that document is gone or its message changed, the group has no sample.
- **Opt-in `text_v2` BM25 full-text search (`TraceStoreOptions.EnableBM25: true`):** Creates a native TreeDB `text_v2` inverted index (`spans_text`) on `error_message` (weight `3.0`), `input_text` (`1.5`), and `output_text` (`1.0`) when `PayloadCipher == nil` (never indexes ciphertext). Routes `ListTraces(Query: "...")` through `SearchText` when enabled and `!Scope.RedactPayloads`, falling back cleanly when disabled or when `Scope.RedactPayloads == true` so redacted payloads cannot be probed via BM25.
  - A text search lists traces newest first. A word with fewer than 1,000 matches is answered from the whole index. A more common word is read in slices of time, newest first, until the page is full or 16 lookups are used.
  - The `search` object in the answer says what was covered. `indexed` is false when only the newest spans were read. `since_ns` is the oldest time searched, and is left out when the whole period was. `older_until` is the `until` value that continues with older matches, and `older_after`, if present, goes with it as `after`. `search_traces` takes both too. A trace with matches on both sides of a page break is listed on both pages. `recent_spans` means the index had no match, so that many of the newest spans since `since_ns` were checked for the text in any field, including IDs, names and tool data, which the index does not hold. If there are more, `older_until` goes on after the last one checked. If more than 32,768 matches in the index, or more than 2,000 spans checked in all fields, have the same nanosecond, some of them can be missing.
  - The index cannot leave out other tenants' spans unless engine RLS is on, and never knows repo or ACL limits. For a caller with such limits only the newest spans are checked. Spans that the caller may not see are skipped and not counted, so that they do not change the matches. Only when more than 20,000 spans must be read does a search stop early because of them, and `older_until` goes on from there, given in full seconds.
  - `GET /api/traces?q=` also returns `match_field` and `match_snippet`, up to 240 bytes around the match in the newest matching span. A caller with redacted payloads gets neither.
- **Stage 0 RLS `Scope` & encryption seam:** Optional `omitempty` fields `tenant_id`, `project_id`, `owner_id`, `acl_groups`, and `sensitivity` are enforced at the query boundary on both columnar and row-scan paths (`Scope.ACLGroups` falls back to row-scan; no unfiltered metadata-direct shortcuts are ever used when `Scope != nil`). Optional `PayloadCipher` encrypts heavy payload fields with span-bound AAD on write and decrypts on read.
- **Pre-write secret redaction & truncation:** `memory.RedactSecrets` replaces credentials, tokens, PEM private keys, and high-entropy secrets in-place with `[REDACTED]`. Payload fields exceeding `MaxPayloadBytes` (default `256 KiB`) are truncated on UTF-8 boundaries with `payload_truncated: true`.
- **Account identifiers are not stored:** `user.email`, `user.id`, `user.account_id`, `user.account_uuid` and `organization.id` are dropped from span, log and resource attributes before write. Use `treedb.owner_id` to record ownership. Spans stored by an earlier version keep them until the raw payload TTL strips `attributes_json`.
- **Reported cost:** `cost_usd` (Claude Code logs), `gen_ai.cost.usd` and `gen_ai.usage.cost` fill the typed `cost_usd` column. Negative and non-finite values are ignored.
- **Estimated cost:** when no cost is reported, `WriteSpans` estimates one from the public list prices in `internal/traces/pricing.go`. `cost_source` is `reported` or `estimated`, and empty on spans stored before this field existed. Totals include estimates. A trace, a rollup and a time-series point have `cost_estimated: true` if any part of their cost is estimated. The cost source is not in the columns, so the columnar path reads matching spans until it finds an estimate. If it reaches its scan limit first, it reports `cost_estimated: true`, because an estimate cannot be ruled out.
  - Nothing is estimated when the model is not in the table, the service tier or cache lifetime has another or unknown price (`auto` counts as unknown unless the answer names the tier), or it is unclear whether the client's token counts include cached or thinking tokens.
  - Codex sends the same token counts on a log event and a span, so only the log event is priced.
  - Prices can change. Edit the table and add a `from` date; stored spans keep their old estimate.

## Hourly totals (`trace_totals`)

Totals of long windows come from one stored block per UTC hour, plus a scan of the spans that no block counts yet. `execution_path` is then `hourly_totals`.

**Rule:** a block exists only if none of the spans it counted has changed since. Span writes and `Prune` first remove the blocks that count an affected span and then change the spans, under the same write lock. If the block cannot be removed, the write fails. Stripping payloads removes a block only if it changes an error group, which happens for encrypted error messages.

**When it is used:** `TraceStore.StartTotals` must have been called, which the multi-repo daemon does. Other stores answer from the spans as before. So do queries with a `session_id`, tenant scopes under engine RLS, and queries whose newest hour alone has more than 20,000 spans without a block.

**Builder:** one goroutine per store. It builds an hour 2 minutes after it ends, and again soon after its block was removed. The block of the current hour grows every 5 minutes. Older hours without a block are filled in from newest to oldest, back to the oldest span or the metadata TTL, with a pause after each hour. No progress is stored: an hour without a marker still has to be built.

**Without a durable log** (`no_wal_fast`), a crash can lose the removal of a block. Such a store therefore drops `trace_totals` when it opens after a crash, and the builder fills it again. After a clean close it keeps the collection: `Close` then leaves the file `.totals_clean_v1`, which names the size and time of `db/index.db`. The next open removes the file and compares both, so the collection is also dropped when another version changed the database in between. Until then, `complete` is false for long windows.

**When storage refuses the collection:** maintenance can move `trace_totals` while changes to it are buffered. Storage then refuses every flush, and with it each checkpoint of the store. So changes to `trace_totals` are flushed at once. If storage still refuses them, a store without a durable log drops the collection, reports `hourly totals are built again`, and fills it in the background. Failing totals do not stop `WriteSpans` in such a store: blocks that could not be removed are ignored until they are replaced.

**Collection:** `template-v1`, no secondary indexes. `m:<hour>` holds `v`, `hour` and `until`; `h:<hour>` also holds `spans` and `data`. `<hour>` is `start_ns` divided by one hour, with 10 digits. `until` is the exclusive end of the counted start times. A block with another version `v` is ignored and built again.

A marker or block that cannot be read counts as missing: queries read the spans of that hour, writes and `Prune` remove both documents, and the builder replaces them. The error callback of the store gets one report per hour. Storage errors still fail the write or query.

`data` is base64. Integers are unsigned varints unless noted:

1. The version, one byte.
2. Seven string lists, each a count and then length and bytes: tenant, repo, client, model, agent, ACL set, error type. An ACL set is the sorted, distinct, lower-case group list, each group with its length in front.
3. The row count, then for each row: six list positions; spans, error spans, latency samples and spans with an estimated cost; input, output, reasoning, cache read and cache create tokens as signed varints; the cost as a little-endian 64-bit float; the latency histogram as a count and pairs of bucket gap and span count; the distinct traces as a count and 8-byte `xxh3` hashes.
4. The error row count, then for each: row position, error type position, 8-byte error group hash, count, newest start within the hour, and how long before that the oldest one started. An hour keeps its 1,000 newest groups. Later ones have hash 0 and are returned as `other`.

Blocks hold no error text. The `sample_message` of a group is read from its newest span.

**Accuracy:** counts, tokens and distinct traces are exact. `p50_latency_ms` and `p95_latency_ms` are within `latency_error_pct` (1%) of the exact value. A duration above 40 days counts as 40 days.

**Covered period:** rollups and time series return `covered_from`, `covered_to` and `complete`. A query reads at most 20,000 spans that no block counts, newest first. If there are more, `complete` is false and everything before `covered_from` is left out. Rollups with a repo, model, agent or tool filter then try the index of that filter, which can still find every match. `truncated` is the opposite of `complete`. The preset windows start on a full UTC hour; an explicit `since` is exact.

**`GET /api/traces/timeseries`** takes the parameters of rollups except `session_id`, and:

- `step=hour` for at most 8 days, or `step=day` for at most 366 days. Days are UTC.
- `group_by=client|model|repo|agent`, optional. The 12 largest groups get a series each, largest first. The rest are merged into one with `other: true` and an empty `key`.
- `top_by=spans|cost`, default `spans`: what makes a group large.

Each point has the start of its step `t`, `spans`, `traces`, `error_spans`, the five token counts, `cost_usd`, `cost_estimated` (left out when false), `latency_samples` and the two percentiles. `traces` is the number of distinct traces in that step and series. One trace can be in several, so these numbers cannot be added up. A covered step without spans has zeros. Steps outside the covered period are left out.

**Going back to a version without this collection:** that version does not remove blocks. Delete `trace_totals` before using a newer version again, or old totals can be wrong. A store without a durable log does this by itself.

## Errors as issues (`trace_issues`)

An issue is one error group: errors of the same kind that share a fingerprint. `ListIssues` and `GetIssue` compute live error counts, trends, error types, agents, repos, clients, and exact all-time `first_seen` directly from the `spans` collection using a **2-pass native columnar query** (`ScanProjectedColumnsParallel` with `EnforceRLS: true`, falling back to row scan only when columnar sidecars are disabled, `Scope.ACLGroups` requires array matching, or an explicit `MaxScanSpans` cap is requested) with **zero dependency on `trace_totals`**:

- **Pass 1 (Window aggregation):** Scans `spans` in `[since, until]` with query and scope filters, prefiltering non-error granules via `status` / `error_type` and grouping by the projected `error_group` column (or strictly by `error_type` when `Scope.RedactPayloads == true`, ignoring `error_group`; encrypted spans group by `"enc:" + error_type`; pre-evolution legacy spans with empty `error_group` fall back cleanly).
- **Pass 2 (Bounded all-time `first_seen` & scoped `last_seen`):** For only the bounded surviving candidate groups (`<= 1,000`, or the single target group in `GetIssue`), scans retained history visible to the caller's `Scope` (zone-pruned by `start_ns < since` when unfiltered up to `now`, or scoped all-time when a query filter or historical `until` is active, with granule-level `PreFilterGranule` pruning that also preserves pre-evolution legacy parts) to compute exact `min(start_ns)` and `max(start_ns)` per group. Any group with a prior span before `since` is `open`; any group with zero prior spans is `new` (`first_seen_complete: true`).
- **Sample fetching (pagination-bounded lookups):** `ListIssues` sorts and slices to the requested page before performing at most `Limit` exact `start_ns` point-range lookups (one per returned page item; each lookup reads 1 span document when timestamps are unique, or all spans sharing that exact nanosecond to break ties deterministically by `(trace_id, span_id)`). Under `Scope.RedactPayloads == true`, `SampleTraceID` is resolved via the same point-range lookup while `SampleMessage` is always suppressed with zero message/PII leakage. `GetIssue` queries up to 20 recent distinct timestamps to return up to 5 distinct-trace samples.

**Collection (`trace_issues` — user overrides only):** `template-v1`, no secondary indexes, persisting **only** explicit user-mutated override records written by `SetIssueResolved` (`resolve` / `reopen`), keyed by fingerprint: `v`, `last_seen`, `resolved_at`, `reopened_at`, and optional `note` / `actor`. It holds no error message text and no names. Normal `WriteSpans` ingestion performs **zero** writes to `trace_issues`.

**How long an override lives:** `Prune` deletes an override record once its recorded `last_seen` is older than `MetadataTTL` and no live error span of that group remains at or after the cutoff (and always deletes damaged records). If the error returns after all its spans and its override were pruned, it is `new` again. Without a `MetadataTTL` no override record is deleted.

**Crash recovery & `no_wal_fast`:** `trace_issues` is never dropped on reopen and requires zero background rebuilds; user resolutions survive crash/reopen directly on disk.

**States:**

| State | Meaning |
| --- | --- |
| `new` | first seen inside the asked period |
| `open` | seen before, not resolved |
| `resolved` | no error started after it was resolved |
| `returned` | an error started after it was resolved |

The state is computed live for each request by joining Pass 1/Pass 2 bounds against the tiny `trace_issues` override map in memory. No background job reopens an issue. A span that arrives late but started before `resolved_at` does not reopen it.

**`GET /api/issues`** takes the filters and periods of rollups, and:

- `state=new|open|resolved|returned|unresolved`. `unresolved` is every state but `resolved`. Without it, all are returned.
- `step=hour` for at most 8 days, or `step=day` for at most 366 days. Without it, the step follows the period.
- `limit` (50, at most 100) and `offset`.

It lists the groups that have an error in the period, largest first: `count`, `first_seen`, `last_seen`, `state`, `resolved_at`, one `trend` number for each entry of `steps`, the 3 largest `agents`, `repos` and `clients` with their `total`, and `sample_trace_id` with `sample_message` of the newest error. The sample is empty when its trace was deleted. `total` counts the issues that match, and `counts` has the number in each state.

**`GET /api/issues/{fingerprint}`** returns one issue with up to 20 names of each kind and up to 5 recent traces in `samples`. **`POST`** to the same path with `{"action":"resolve"}` or `{"action":"reopen"}` changes it for everybody and returns it.

**What is left out:**

- `covered_from`, `covered_to` and `complete` report whether the full requested period was scanned (an explicit caller `MaxScanSpans` cap can truncate and set `complete: false`, `first_seen_complete: false`).
- `other` counts the errors past 1,000 distinct groups per request. They are in no issue, so counts can be too low when it is not 0.
- `first_seen_partial` on an issue means older history could not be verified (e.g., an explicit `MaxScanSpans` cap truncated the scan, or the group's override record is damaged). Such an issue is `open` and not `new`. `first_seen_complete` is false when any issue has it.
- `last_seen` can be later than `until` when querying a historical period or filtered subset, because `first_seen` and `last_seen` span all retained errors visible to the caller's `Scope`.

**Limited callers** (tenant, access groups, repos or engine RLS) get `first_seen` and `last_seen` strictly from spans their `Scope` may read. They see whether an issue is resolved (against their own scoped `last_seen`), `can_resolve` is false, and `POST` returns 403. An issue they may not see returns the same 404 as one that does not exist. **Callers with redacted payloads** ignore `error_group`, get one group per `error_type` (`grouped_by` is `error_type`) with zero sample messages and no resolved state, and cannot resolve.

## Trace summaries (`trace_summaries`)

Trace list views (`GET /api/traces` and `TraceStore.ListTraces`) read one compact summary document per trace from the `trace_summaries` TreeDB collection instead of scanning thousands of spans in long sessions. `execution_path` is then `trace_summaries`, `scanned_spans` is `0`, and `summaries_read` reports how many summary rows were read.

**Collection:** `template-v1`, zero payload text and zero ciphertext, primary key `s:<trace_id>` (plus versioned state marker `m:state`), and scalar secondary indexes on `last_span_ns_desc`, `start_ns`, and `dirty_flag`.

**Crash safety & `no_wal_fast`:** Under `ProfileCommandWALDurable`, `WriteSpans` marks each affected `s:<trace_id>` row `dirty: true` (`dirty_flag: 1`, conservative `last_span_ns_desc`) before mutating `spans` under the write lock, then applies an O(1) incremental update for clean new-span batches (or queues overwritten traces for background rebuild). If the process crashes between the `spans` write and the clean summary update, the row stays marked dirty so queries fall back cleanly and the background worker rebuilds it from `spans`. Under `no_wal_fast`, a crash can reorder writes across collections, so `OpenTraceStore` drops `trace_summaries` after a crash and rebuilds it in the background from `spans` without blocking startup or reads. After a clean close it keeps the collection: `Close` leaves `.summaries_clean_v1` (with the size and time of `db/index.db`) only when there were no close errors, no unresolved `pendingRebuild` or `activeRebuilds` entries, no `unreadable` traces, no pending `refill` or `backfilling`, no unreconciled `Prune` mutations, and no `dirty_flag: 1` rows. The next open removes the file and compares both `db/index.db` values before opening the database, so the collection is also dropped when another version changed the database in between. When kept with a ready `m:state` and zero dirty rows, summaries serve immediately without a full startup backfill.

**When storage refuses the collection:** maintenance can move `trace_summaries` while changes to it are buffered. Storage then refuses every flush, and with it each checkpoint of the store. So changes to `trace_summaries` are flushed at once. If storage still refuses them, a store without a durable log drops the collection, reports `trace summaries are built again`, and fills it in the background. Failing summaries do not stop `WriteSpans` in such a store: any affected or unwritten trace is treated as unreadable so `ListTraces` falls back to the span scan until the summary is rebuilt. Durable stores keep the collection and still return `prepareSummariesWrite` errors.

**When it is used:** `TraceStore.StartSummaries` must have been called, which the multi-repo daemon does. Until the background backfill finishes, `ListTraces` falls back cleanly to the span scan. Queries with a text `Query`, custom `MaxScanSpans`, `UntilNs`, per-span filters (`agent_id`, `session_id`, `client`, `model`, `tool_name`, `status`), engine-enforced tenant RLS scopes (`engineScoped`), mixed-tenant/repo/ACL traces under `Scope`, or dirty/unreconciled-prune rows also fall back cleanly to the span scan. For `SinceNs > 0` without `UntilNs`, summaries match by `last_span_ns_desc`, recompute small straddling traces of `<= 128` spans for exact window counts, and fall back cleanly for larger straddlers or failed recomputations so pre-window spans/tokens/cost are never returned as windowed data. A hard 2,000-row summary scan ceiling falls back cleanly to the indexed span path if exhausted before filling a page and its lookahead.

**Going back to a version without this collection:** that version does not mark or update `trace_summaries`. Delete `trace_summaries` before using a newer version again, or summaries can be stale. A store without a durable log does this by itself.

**Dashboard cache & error logging:** `GET /api/traces` uses a bounded (64-entry), 4-second singleflight cache keyed by all query filters (using the relative `window` label when no explicit `since` is given), pagination, the full RLS `SecurityContext` (`tenant_id`, sorted `allowed_repos`, sorted `acl_groups`, `redact_payloads`, plus raw presence flags matching `titleTraces`), and any engine RLS `Principal` carried by the request context. Errors are never cached. Any HTTP 500 from `/api/traces`, `/api/traces/{trace_id}`, `/api/traces/{trace_id}/spans/{span_id}`, `/api/traces/rollups`, or `/api/traces/timeseries` (including inside `POST /api/batch`) is logged as `[http-error]` with redacted `q`.

## Two-Tier TTL Pruning & TreeDB Self-Maintenance

The multi-repo daemon runs only pure application-level TTL pruning (`TraceStore.Prune`, daily). Storage compaction (value-log rewrite/GC, leaf-generation pack/GC, `index.db` online vacuum), `typed_column_part` compaction, and `text_v2` BM25 index maintenance are handled automatically inside TreeDB by its built-in background maintainers (`bgStorageMaintainWorker` + `CollectionManager` auto-maintenance hooks + `bgVac`):

- **Tier 1 (`RawPayloadTTL`, default `14d`):** strips heavy payload fields (`input_text`, `output_text`, `tool_args_json`, `tool_result_text`, `error_message`, `attributes_json`) while preserving typed metadata, `error_type`, token counts, latency, and `cost_usd` for long-term rollups. The fingerprint of a plain error message stays in `error_group`, so error groups do not change when the text is removed. It is never set from encrypted text, and a caller with redacted payloads does not see it.
- **Tier 2 (`MetadataTTL`, default `90d`):** deletes expired `SpanRecord` documents and the issue records of errors not seen since; TreeDB's built-in background maintainers reclaim dead value-log, leaf-log, `index.db`, `text_v2`, and typed-storage space automatically without stalling live ingestion.
- **Explicit operator compaction:** Offline or on-demand compaction remains available via `treedb-repo-mcp db compact` (and `TraceStore.CompactIfNeeded` without locking out concurrent span writers).
- **Dashboard storage hygiene:** `traces-db` is registered in `/api/dashboard` (`storage_hygiene.databases`) alongside `control-db`, `global-memory`, and mounted repository databases.

## Verified 4-Axis Benchmark (`BenchmarkTracesWedge`)

Same-hardware before/after comparison on **Apple M3 (`darwin/arm64`)**, **50,000 synthetic LLM/agent spans** (~2.5 KiB prompt/response/tool payloads each, ~125 MiB raw JSON spread uniformly over 30 days, 5% error rate, 25 planted prompt/error needles), **3 runs (`-count=3`)**, median values reported.

Reproduction command (uses `b.TempDir()` with automatic cleanup; override corpus via `TREEDB_TRACES_BENCH_SPANS=100000`):

```sh
GOWORK=off go test -v -run=^$ -bench=BenchmarkTracesWedge -benchmem -count=3 -timeout=20m -trimpath ./internal/traces/...
```

### 1. Rollup Latency, Doc Fetches & Allocations (`ComputeRollups`, 50,000 spans)

| Window | Spans | `row_scan` (Baseline) | `typed_column_part` (After) | Speedup | Doc Fetches (`row` → `col`) | `allocs/op` (`row` → `col`) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| **30d** | 50,000 | `346.3 ms` | **`23.81 ms`** | **`14.5×`** | `50,000` → **`4`** | `785,787` → **`74,472`** (`10.6×` fewer) |
| **7d** | 11,667 | `93.26 ms` | **`21.52 ms`** | **`4.33×`** | `11,667` → **`4`** | `183,476` → **`70,415`** (`2.6×` fewer) |
| **24h** | 1,667 | `12.10 ms` | `19.32 ms` | `0.63×` *(note 1)* | `1,667` → **`4`** | `26,348` → `69,364` |
| **1h** | 70 | `0.47 ms` | `20.01 ms` | `0.02×` *(note 1)* | `70` → **`3`** | `1,243` → `69,190` |

This table predates error grouping by message. The columnar path now reads one document per matching error span. In this corpus 5% of spans are errors, so on a 10-core Linux host the columnar rollup went from `9.8 ms` to `13.5 ms` for `7d` (`4` → `583` doc fetches) and from `14.0 ms` to `30.8 ms` for `30d` (`4` → `2,500`). The row scan reads the same documents as before (`50.9 ms` → `52.8 ms` and `221.0 ms` → `233.9 ms`).

### 2. Full-Text Prompt & Error Search (`ListTraces(Query: "...")`, 50,000 spans, 25 matches)

| Query | `linear_scan` (Baseline) | `bm25_text_v2` (After) | Speedup | `B/op` (`linear` → `bm25`) | `allocs/op` (`linear` → `bm25`) |
| --- | ---: | ---: | ---: | ---: | ---: |
| **Prompt needle** (`quasar_compaction_stall_42`) | `510.7 ms` | **`0.589 ms`** | **`867×`** | `276.3 MB` → **`7.87 MB`** (`35.1×` less) | `1,085,682` → **`954`** (`1,138×` fewer) |
| **Error needle** (`deadline_exceeded_shard_99`) | `572.8 ms` | **`0.565 ms`** | **`1,013×`** | `276.3 MB` → **`7.87 MB`** (`35.1×` less) | `1,085,582` → **`903`** (`1,202×` fewer) |

### 3. Ingest Throughput, WAL-Excluded Disk & Memory (50,000 spans, ~125 MiB raw JSON)

| Mode | Ingest (Median) | WAL-Excluded Disk | Bytes/Span | Post-Prune Reclaim | `HeapInuse` / Peak RSS |
| --- | ---: | ---: | ---: | ---: | ---: |
| `row_only` (`NoWALFast`, baseline) | `43,751 spans/s` | **`11.85 MiB`** | `248.5 B/span` | `0.34 MiB` | `452.6 MiB` / `730.8 MiB` |
| `columnar_only` (`CommandWALDurable` + 18 cols) | `20,215 spans/s` | `51.42 MiB` (`col=4.06 MiB`) | `1,078.4 B/span` | **`18.43 MiB`** (`32.99 MiB` after) | `1,133 MiB` / `1,208 MiB` |
| `columnar_bm25` (`CommandWALDurable` + 18 cols + `text_v2`) | `7,309 spans/s` | **`19.12 MiB`** (`col=2.30 MiB`) | `401.1 B/span` | `0.00 MiB` *(note 2)* | `1,128 MiB` / `2,259 MiB` |

*Honest caveats:*
1. **Narrow windows (`1h`/`24h`):** On 100 uncompacted 500-row parts, `ScanProjectedColumnsParallel` pays `~19 ms` / `61.8 MB/op` fixed part-header parsing overhead before zone-map pruning, so `start_ns_desc` B+Tree range scan is faster for tiny windows while `typed_column_part` delivers `4.33×–14.5×` speedups on `7d`/`30d` rollups.
2. **BM25 ingest tradeoff:** Opt-in `EnableBM25` trades ingest throughput (`20,215 → 7,309 spans/s`) for `867×–1,013×` faster sub-millisecond full-text prompt/error search at only `401.1 B/span` WAL-excluded disk.
3. **Reference architectural note (not a live head-to-head run):** Traditional multi-service LLM observability stacks (e.g., Langfuse + ClickHouse + Postgres + Redis + MinIO) run 4–5 separate server processes/containers; `treedb-repo-mcp` runs code search, agent memory, and OTLP trace observability inside a single static binary.
