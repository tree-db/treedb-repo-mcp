# GitHub CI Physical Release Packs & Incremental Indexing

`treedb-repo-mcp` includes a reusable GitHub Action ([`action.yml`](../action.yml)) and portable physical release-pack commands (`pack`, `verify-pack`, `fetch`, `cache`, `--pack`) so repositories automatically publish verified, ready-to-query TreeDB databases to GitHub Releases on every push — and any laptop, coding agent, or multi-repo MCP server can query them in seconds with **zero `git clone`** and **zero re-indexing**.

See [`.github/workflows/treedb-index.yml`](../.github/workflows/treedb-index.yml) for the live dogfood workflow publishing `snissn/treedb-repo-mcp`'s own physical pack on every push to `main`.

## 2-Step Workflow

### Step 1: Publish Verified Physical Packs in CI

Add `.github/workflows/treedb-index.yml` to any repository:

```yaml
name: TreeDB Physical Index

on:
  push:
    branches: [main]
  workflow_dispatch:

concurrency:
  group: treedb-release-treedb-index-latest
  cancel-in-progress: false

permissions:
  contents: write

jobs:
  index:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
        with:
          fetch-depth: 0
      - uses: snissn/treedb-repo-mcp@main
        with:
          embed-preset: lexical          # or embeddinggemma-2 (default), jina-code-v2, qwen3-embedding-0.6b
          pack-format: physical          # default: verified SHA-versioned .tar.zst physical TreeDB
          release-tag: treedb-index-latest
          retain-assets: "3"
```

### Step 2: Query from Any Laptop or Agent (Zero Clone)

Serve the published physical pack directly over MCP (stdio or Streamable HTTP) with optional background hot-swap refresh, run one-shot CLI queries, or let a multi-repo daemon auto-hydrate via `register_repo`:

```bash
# Serve MCP over stdio with zero git clone and automatic 60s background hot-swap refresh
treedb-repo-mcp mcp --pack owner/repo --refresh-interval 60s

# Or serve over Streamable HTTP (exposes /mcp and /health)
treedb-repo-mcp mcp --pack owner/repo --refresh-interval 60s --http 127.0.0.1:7337

# One-shot zero-clone CLI queries (BM25F, AST symbols, exact phrase)
treedb-repo-mcp query --pack owner/repo --target code "SyncRepo"
treedb-repo-mcp query --pack owner/repo --target symbol --defs-only "PackPhysicalStore"
treedb-repo-mcp status --pack owner/repo

# Pre-fetch / pin a specific tag or inspect/prune the local pack cache (~/.cache/treedb-repo-mcp/packs)
treedb-repo-mcp fetch owner/repo@treedb-index-latest
treedb-repo-mcp fetch owner/repo@v1.0.0
treedb-repo-mcp fetch owner/repo@v1.0.0 --offline
treedb-repo-mcp cache ls
treedb-repo-mcp cache prune --budget-bytes 4294967296
```

In multi-repo daemon mode, calling `register_repo(github_repo="owner/repo")` on first registration (when the repository's local TreeDB `DBDir` does not yet exist) automatically checks for a verified physical release pack on `treedb-index-latest` first (falling back to legacy snapshots or local indexing when absent) and hydrates the store in seconds; existing local stores are preserved and updated incrementally instead.

## How Physical Release-Pack CI Works

1. **Incremental cache restore:** `actions/cache@v4` restores the previous TreeDB `data-dir` from the prior commit on `main`, and caches quantized GGUF/ONNX model weights (`~/.cache/treedb-embed-models/`) for non-lexical presets.
2. **Cache-miss release bootstrap (`bootstrap-from-release: "true"`):** When `actions/cache` misses (e.g., after GitHub's 7-day cache expiration) and `$DATA_DIR/treedb/index.db` is absent in `physical` mode, the action runs a best-effort:
   ```bash
   treedb-repo-mcp fetch "${GITHUB_REPOSITORY}@${TAG}" --into "$DATA_DIR" --yes --allow-fingerprint-mismatch=false
   ```
   (passing `GITHUB_TOKEN` and matching `--embed-preset` / `--embed-dims` / `--embed-url` when non-lexical). If bootstrap fails (first run, 404, or embedding fingerprint changed), any partial `$DATA_DIR` is wiped cleanly before proceeding to a cold `pack --sync`.
3. **Incremental diff + deterministic physical pack:** `treedb-repo-mcp pack --sync` diffs `indexed_sha..HEAD`, runs `Maintain` + `Checkpoint` to produce a WAL-excluded portable physical TreeDB directory, closes the store, and runs `treedb.PrepareSnapshot` (`treedb.dev >= v0.1.24`) via `releasepack.PrepareAndPackPhysicalStore` before staging artifacts atomically into `--out`. For `--sync=false`:
   - With `--checkpoint=true` (default), `pack` clones the borrowed source under a shared read lock, rebinds and SHA-256-verifies the private copy, runs `Maintain` + `Checkpoint` + `PrepareSnapshot` on the private copy without modifying the source or its `LOCK`, and deletes the private copy on all exits.
   - With `--checkpoint=false`, `pack` verifies the source in place under a shared read lock (requiring an existing regular `LOCK` file), checks that the metadata cut did not change, and fails closed if consolidation is required on a sparse layout with more than 4 segment files. Clean `command_wal_durable` stores likewise use verification-only preparation under the same small-layout bound.
   The verified cut is packaged into:
   - `treedb-index-<shortsha>.tar.zst` (deterministic streaming zstd tar archive)
   - `treedb-index-manifest.json` (format/schema metadata, per-file SHA-256 inventory, archive SHA-256, and embedding fingerprint)
   - `treedb-index.sha256` (standard SHA-256 checksum sidecar)
4. **Fail-closed verification gate:** Before uploading anything to GitHub Releases, the action runs `treedb-repo-mcp verify-pack --dir "$OUT_DIR"`, verifying archive checksums, bounded streaming extraction, embedded-vs-outer manifest equality, per-file digests, read-only TreeDB open, and a live smoke query.
5. **Release planning and publication:** The action creates a missing release with `--latest=false`, enumerates every asset page, reads the live manifest, and calculates the peak for the new generation and public metadata. It requires a matching plan before uploads or pruning. The calling workflow must serialize all physical publishers and manual repairs for the same repository and tag. Use the same tag-specific concurrency group in every workflow for that tag, with `cancel-in-progress: false`.
6. **Generation first:** The publisher verifies local asset digests before pruning and verifies remote bytes and the Range layout before changing public metadata. It keeps generation assets immutable, writes a rollback record and the checksum alias, uploads the manifest last, and reads back both public files before retiring old generations. Readers prefer the generation-specific checksum and can fall back to `treedb-index.sha256` on older packs.

### Capacity and dry runs

After running `verify-pack`, preview capacity with the same pack directory and reader pins the writer will use:

```bash
python3 scripts/release_assets.py --repo owner/repo --tag treedb-index-latest --dir /tmp/treedb-out
```

Pass `--remote` for packs built with remote layout, and `--pins "stem1 stem2"` to protect active reader leases. Manual publishers can also supply a whitespace-separated `--pins-file PATH`. The publisher re-reads that file before the first writes and before retirement. The output includes the current, unpruned peak and planned peak counts, exact preflight deletions, and the plan ID. It accounts for GitHub's 1,000-asset limit and requires every new asset to be strictly under 2 GiB. A manual write requires `--apply PLAN_ID --serialized` while holding the same writer slot as CI. The publisher checks the plan and inventory again before writes and checks for unexpected changes after pruning.

Enable `reclaim-expired-orphans: "true"` in the action or `--reclaim-expired-orphans` in the CLI only after verifying the tag's writer history. Every writer must reserve the recognized run/attempt namespace for TreeDB packs and replace the manifest with a newly uploaded asset on each promotion or restoration. Use the live manifest's immutable asset creation time as the cutoff. When every recognized asset of a distinct generation arrived strictly after that cutoff and has aged at least 48 hours, the generation never became current on the tag. The planner protects the live generation, all possibly published rollback generations, pinned readers, newer assets in their grace period and ambiguous or foreign names. It prunes whole proven orphan groups only when capacity requires it. If the tag's writer history or reader pins cannot be established, leave reclamation disabled.

### Promotion gaps and recovery

GitHub replaces public metadata by deleting and reuploading each asset. Fresh discovery retries a missing physical manifest for up to 30 seconds when the asset URL returns 404 or the release lists a rollback record. Existing readers can continue to use the previous generation's immutable assets and checksum. Discovery skips unfinished uploads so readers can use a historical pack's checksum alias until its versioned checksum is available. A caught promotion failure restores the prior public files from `treedb-index-rollback-<generation>.json` when their live values still belong to the transaction.

If a process exits during a promotion, keep the same tag writer lock and rerun the planner with the exact original pack directory. Apply the new plan ID. Verified immutable assets are reused and a zero-byte GitHub `starter` slot for a planned asset is replaced. If the original pack is unavailable and the public manifest is still missing, use the staged generation's rollback record to recover the exact `previous_checksum` and `previous_manifest` bytes under the writer lock. Check those bytes against the old generation's immutable assets, restore the checksum alias first and upload the manifest as a new asset last, then verify both by reading them back before releasing the lock.

After a verified promotion, the publisher keeps the active pack and at least `retain-assets - 1` complete prior packs. It preserves active reader pins and gives a retired generation at least 48 hours after its recorded replacement. The calling workflow must provide active reader pins to `protected-generations`. Legacy history without a verifiable retirement record and ambiguous assets are preserved.

### Building & Verifying Packs Locally

```bash
# Sync + checkpoint + emit physical pack artifacts
treedb-repo-mcp pack --sync \
  --repo /path/to/repo \
  --github-repo owner/repo \
  --data-dir /tmp/treedb-data \
  --out /tmp/treedb-out \
  --git-ref refs/heads/main \
  --tag treedb-index-latest \
  --embed-preset lexical

# Verify archive checksums, manifest integrity, read-only open, and smoke query
treedb-repo-mcp verify-pack --dir /tmp/treedb-out
```

## Action Inputs & Outputs

| Input | Default | Description |
| --- | --- | --- |
| `pack-format` | `physical` | `physical` (verified SHA-versioned `.tar.zst` physical TreeDB pack) or `legacy` (logical JSONL `treedb-index.tar.gz` snapshot). |
| `retain-assets` | `"3"` | Completed generations to keep after verified promotion, with a minimum of three and additional grace and pin protection. |
| `reclaim-expired-orphans` | `"false"` | Allow capacity recovery for expired generations with verified unpublished provenance. |
| `protected-generations` | `""` | Space-separated generation stems with active reader leases. |
| `bootstrap-from-release` | `"true"` | Best-effort `fetch --into` bootstrap from `$TAG` when `actions/cache` misses in `physical` mode. |
| `embed-preset` | `embeddinggemma-2` | Embedding preset (`embeddinggemma-2`, `embeddinggemma-2-q8`, `embeddinggemma-2-256`, `jina-code-v2`, `jina-code-v2-onnx`, `qwen3-embedding-0.6b`, `qwen3-embedding-0.6b-512`, or `lexical`). |
| `embed-dims` | `""` | Optional Matryoshka dimension override. |
| `embed-url` | `""` | Optional external OpenAI-compatible embedding base URL (skips local CPU embedder startup). |
| `embed-api-key-env` | `""` | Optional env var name holding the API key for `embed-url`. |
| `release-tag` | `treedb-index-latest` | Rolling GitHub Release tag for publishing pack/snapshot assets. |
| `include-github` | `"false"` | Also index GitHub issues, PRs, and review comments. |
| `publish-release` | `"true"` | Upload artifacts to GitHub Release (set `"false"` on PR dry runs). |
| `treedb-bin` | `""` | Optional path to prebuilt `treedb-repo-mcp` binary. |
| `github-token` | `${{ github.token }}` | Token for release upload, bootstrap fetch, and optional GitHub indexing. |

Outputs: `manifest-path`, `archive-path`, `checksum-path` (physical mode), `indexed-sha`, and `pack-format`.

### Legacy Snapshot Fallback (`pack-format: legacy`)

Callers that still consume logical JSONL snapshots (`treedb-index.tar.gz` + `treedb-snapshot-manifest.json` via `treedb-repo-mcp snapshot` / `treedb-repo-mcp pull`) can opt into the legacy format without changing workflows:

```yaml
- uses: snissn/treedb-repo-mcp@main
  with:
    pack-format: legacy
    embed-preset: embeddinggemma-2
    release-tag: treedb-index-latest
```

## Supported CPU/CI Embedding Presets

Run `treedb-repo-mcp embed-presets` to inspect all built-in presets, or see [`benchmarks/ci-embedders/RESULTS.md`](../benchmarks/ci-embedders/RESULTS.md) for the full 4-vCPU benchmark table:

| Preset | Model & Quant | Runtime | Dims | Size | 4-vCPU 20-ch PR | Query p50 | Hyb MRR@10 | Best For |
|---|---|---|---:|---:|---:|---:|---:|---|
| **`embeddinggemma-2`** *(default)* | EmbeddingGemma 2 UD-Q4_K_XL | `llama.cpp` | 768 | 168 MB | 14.3 s | 22 ms | **0.797** | Best overall CI/CPU default |
| `embeddinggemma-2-q8` | EmbeddingGemma 2 Q8_0 | `llama.cpp` | 768 | 296 MB | 18.9 s | 34 ms | **0.800** | Highest precision on CPU |
| `embeddinggemma-2-256` | EmbeddingGemma 2 UD-Q4_K_XL | `llama.cpp` | 256 (MRL) | 168 MB | 14.3 s | 22 ms | **0.780** | 3× smaller vector storage |
| `jina-code-v2` | Jina Code V2 Q4_K_M | `llama.cpp` | 768 | 104 MB | **9.4 s** | 14 ms | 0.731 | Fastest ultra-light CPU |
| `jina-code-v2-onnx` | Jina Code V2 INT8 ONNX | `onnxruntime` | 768 | 154 MB | 10.8 s | **7 ms** | 0.739 | Pure ONNX CPU (zero PyTorch) |
| `qwen3-embedding-0.6b` | Qwen3-Embedding-0.6B Q8_0 | `llama.cpp` | 1024 | 610 MB | 39.0 s | 89 ms | 0.730 | 32K long-context retrieval |
| `bge-m3` | BAAI/bge-m3 | `openai_compat` | 1024 | 2.3 GB | 1.5 s (GPU) | - | 0.743 | Dedicated GPU servers |
| `lexical` | None (BM25F + AST symbols) | none | 0 | 0 MB | <0.1 s | <1 ms | 0.720 | Zero-dependency instant CI |

## CI-Friendly Retrieval Quality (#41)

- **Zero-GPU code-aware lexical default (`TextAnalyzerCode`):** All TreeDB text-v2 indexes default to `collections.TextAnalyzerCode` with English stemming and `store.ConservativeStopWords`. Compound identifiers — camelCase (`useEffectEvent` → `"effect event"`), snake_case (`open_backend_cached` → `"backend cached"`), acronyms (`HTTPServerConfig` → `"http server"`), and package/path segments (`github.com/snissn/gomap/TreeDB` → `"treedb"` / `"tree db"`) — achieve **100% Recall@1 / 1.00 MRR** in `TestCodeAnalyzerRetrievalEval` (vs. 40% Recall@1 / 0.40 MRR on legacy `TextAnalyzerSimple`, which misses camelCase/acronym splits).
- **Measured analyzer cost (`BenchmarkCodeAnalyzer`, Apple M3, `go test -bench=BenchmarkCodeAnalyzer -benchmem ./internal/search/...`):**
  - Go chunk: ~118 µs/op (`3.70 MB/s`, `6,544 B/op`, `88 allocs/op`)
  - TypeScript chunk: ~95 µs/op (`4.93 MB/s`, `6,512 B/op`, `86 allocs/op`)
  - Python chunk: ~134 µs/op (`3.34 MB/s`, `6,512 B/op`, `86 allocs/op`)
  - Combined Go+TS+Python: ~281 µs/op (`4.82 MB/s`, `26,240 B/op`, `240 allocs/op`)
- **Optional lightweight CI embedding presets:** Choose `embed-preset: lexical` for zero-dependency sub-second CI packs, `embed-preset: embeddinggemma-2-256` (256-dim Matryoshka via `scripts/ci_embed_llama.sh`, 3× smaller vectors, 0.780 hybrid MRR@10), or `embed-preset: jina-code-v2-onnx` (INT8 ONNX Runtime via `scripts/ci_embed_onnx.py`, 7 ms query p50, zero PyTorch).
- **Manifest provenance (`text_analyzer` & `text_analyzer_fingerprint`):** `treedb-index-manifest.json` records `text_analyzer` (default `"code"`) and a deterministic `text_analyzer_fingerprint` encoding the analyzer, stemmer, and normalized stopword set (e.g. `code:stem=english:sw=28:<sha256-prefix>`). Both fields are `omitempty` so legacy packs without them remain backward-compatible, while `verify-pack` enforces strict outer-vs-embedded parity when present.
