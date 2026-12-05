# LLM Traces Storage (`traces-db`)

`treedb-repo-mcp` persists LLM and agent observability spans in a dedicated TreeDB database (`traces-db`) isolated from `control-db` and mounted repository databases.

## Configuration

In multi-repo daemon mode (`repos.toml` / `repos.json`):

```toml
# Optional: defaults to sibling "traces-db" next to control_db_dir (or repos.toml)
traces_db_dir = "/path/to/traces-db"

# Optional: set true (or pass --disable-traces-db to `treedb-repo-mcp daemon`) to disable traces-db
disable_traces_db = false
```

## Schema, Redaction & Encryption Seam

- **Collection:** `spans` (`DocumentFormatTemplateV1`) with native TreeDB secondary indexes on `trace_id`, `session_id`, `agent_id`, `repo`, `model`, `tool_name`, `status`, `start_ns`, and `tenant_id`.
- **Stage 0 RLS fields:** optional `omitempty` fields `tenant_id`, `project_id`, `owner_id`, `acl_groups`, and `sensitivity` carry zero overhead when unset.
- **Encryption seam:** optional `TraceStoreOptions.PayloadCipher` encrypts heavy payload fields (`input_text`, `output_text`, `tool_args_json`, `tool_result_text`, `error_message`, `attributes_json`) with span-bound AAD on write and decrypts on read, recording `payload_enc_alg` and `payload_key_id`. When `nil`, `TraceStore` uses the zero-overhead plaintext fast path.
- **Pre-write secret redaction & truncation:** `memory.RedactSecrets` replaces credentials, tokens, private key blocks, and high-entropy secret assignments in-place with `[REDACTED]` without truncating surrounding prompt text. Payload fields exceeding `MaxPayloadBytes` (default `256 KiB`) are truncated on valid UTF-8 boundaries with `...[truncated]` and `payload_truncated: true`.

## Two-Tier TTL Pruning & Storage Hygiene

The multi-repo daemon maintenance loop runs `TraceStore.Prune` (daily) and `TraceStore.CompactIfNeeded` (hourly):

- **Tier 1 (`RawPayloadTTL`, default `14d`):** strips heavy payload fields (`input_text`, `output_text`, `tool_args_json`, `tool_result_text`, `error_message`, `attributes_json`) while preserving typed metadata, `error_type`, token counts, latency, and `cost_usd` for long-term rollups.
- **Tier 2 (`MetadataTTL`, default `90d`):** deletes expired `SpanRecord` documents and reclaims dead value-log and leaf-log space via `CompactIfNeeded`.
- **Dashboard storage hygiene:** `traces-db` is registered in `/api/dashboard` (`storage_hygiene.databases`) alongside `control-db`, `global-memory`, and mounted repository databases.

*(OTLP/HTTP ingestion `--otlp-http` and the Trace Explorer query API/UI are added in follow-up issues #277 and #278.)*
