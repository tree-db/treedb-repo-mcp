# Agent Token-Diet A/B Benchmark (`git grep` + `read_file` vs. `treedb-repo-mcp`)

Controlled, deterministic retrieval benchmark measuring the **exact context-window payload** (production indented MCP JSON UTF-8 bytes and estimated tokens at `ceil(bytes / 4)`), query latency, target localization (`hit@1` / `hit@5`), and commit-pinning verification (`drift == false`) across **15 real code-navigation, symbol-definition, exact-phrase, and historical commit-overlay tasks** on `snissn/treedb-repo-mcp` (`3b2a3791b17f`).

## Headline Scorecard

| Metric | Baseline A: `git grep` + Top-3 `read_file` | Baseline B (Conservative): `git grep` + Top-1 `read_file` | Treatment: `treedb-repo-mcp` (Commit-Pinned) |
| --- | ---: | ---: | ---: |
| **Total context payload (bytes)** | `1116300` | `518495` | **`76888`** |
| **Total estimated tokens (`ceil(bytes/4)`)** | `279081` | `129630` | **`19228`** |
| **Token reduction (TreeDB vs. arm)** | **`14.51×` (`-93.1%`)** | **`6.74×` (`-85.2%`)** | `1.00×` |
| **Target localization (`hit@1` / `hit@5`)** | `8/15` / `14/15` | `8/15` / `14/15` | **`14/15` / `15/15`** |
| **Query latency (p50 / p95)** | `39.37 ms` / `49.32 ms` | `23.52 ms` / `31.16 ms` | **`14.42 ms` / `76.64 ms`** |
| **Commit-pinned `drift == false`** | `15/15` | `15/15` | **`15/15`** |

*One-time index build cost:* `399.7 ms` (`88` files, `811` chunks, `1049` AST symbols, pure lexical + AST, zero embeddings).

## Per-Task Breakdown

| Task | Category | Baseline Top-3 Tokens | Baseline Top-1 Tokens | TreeDB Tokens | Reduction (vs Top-3 / Top-1) | Baseline `hit@1` | TreeDB `hit@1` | TreeDB ms | Overlay Files |
| --- | --- | ---: | ---: | ---: | ---: | :---: | :---: | ---: | ---: |
| `sym-search-unified` | `symbol` | `22584` | `8130` | **`1812`** | `12.5×` / `4.5×` | no | yes | `28.66` | `0` |
| `sym-get-file-context-ref` | `symbol` | `28721` | `12011` | **`1708`** | `16.8×` / `7.0×` | no | yes | `27.71` | `0` |
| `sym-resolve-repo-configs` | `symbol` | `17908` | `6776` | **`1602`** | `11.2×` / `4.2×` | no | yes | `20.90` | `0` |
| `sym-scan-secrets` | `symbol` | `10724` | `7368` | **`1170`** | `9.2×` / `6.3×` | no | yes | `17.76` | `0` |
| `code-sync-durable` | `code` | `22303` | `3780` | **`1549`** | `14.4×` / `2.4×` | no | yes | `15.89` | `0` |
| `code-invalidate-clean-base` | `code` | `34040` | `12022` | **`1381`** | `24.6×` / `8.7×` | yes | no | `13.01` | `0` |
| `code-scalar-prefilter-memories` | `code` | `38077` | `7340` | **`1487`** | `25.6×` / `4.9×` | yes | yes | `14.42` | `0` |
| `code-interspersed-flags` | `code` | `3189` | `3189` | **`1361`** | `2.3×` / `2.3×` | yes | yes | `12.17` | `0` |
| `code-commit-drift-diff` | `code` | `7268` | `7268` | **`1304`** | `5.6×` / `5.6×` | yes | yes | `11.54` | `0` |
| `phrase-ref-repo-source` | `phrase` | `30781` | `30781` | **`652`** | `47.2×` / `47.2×` | yes | yes | `9.94` | `0` |
| `phrase-40-64-hex` | `phrase` | `7228` | `7228` | **`640`** | `11.3×` / `11.3×` | yes | yes | `9.28` | `0` |
| `phrase-uncommitted-changes` | `phrase` | `4056` | `4056` | **`908`** | `4.5×` / `4.5×` | yes | yes | `10.02` | `0` |
| `phrase-exceeds-max-file-bytes` | `phrase` | `14996` | `11912` | **`1172`** | `12.8×` / `10.2×` | yes | yes | `10.64` | `0` |
| `overlay-v020-server-version` | `overlay` | `18850` | `1394` | **`1101`** | `17.1×` / `1.3×` | no | yes | `76.64` | `12` |
| `overlay-v020-build-status` | `overlay` | `18356` | `6375` | **`1381`** | `13.3×` / `4.6×` | no | yes | `38.11` | `12` |

## Methodology & Transparency Notes

- **Deterministic tool-output measurement (not noisy LLM-loop guessing):** This benchmark measures the exact bytes returned by retrieval tools into an agent's context window (using `treedb-repo-mcp`'s production indented JSON serializer `json.MarshalIndent(..., "", "  ")`) for identical ground-truth tasks at the exact same pinned git commit. End-to-end LLM session token savings also depend on model planning behavior and follow-up turns.
- **Apples-to-apples context delivery:** For symbol and historical overlay tasks (`fetch_context: true`), the TreeDB arm counts **both** the `find_symbol` JSON response (plus any fallback search response) **and** a targeted commit-pinned `get_file_context` call (`ordinal=-1`, returning all chunks overlapping a `30`-line window around the hit, failing loudly if 0 chunks are returned) so both arms deliver inspectable source code.
- **Conservative baseline included:** Because some agents read only the first grep-matched file while others read 2–4 candidates, we report both Top-3 file reads and Top-1-only file reads.
- **Token estimator:** `ceil(utf8_bytes / 4)` is used as a deterministic cross-model token estimator alongside exact raw UTF-8 byte counts in [`results.json`](results.json).

## Reproduce

```bash
go run ./cmd/token-diet-bench \
  --repo . \
  --ref 3b2a3791b17fa1fb654fed6d9b131b5803ec59e6 \
  --read-top-files 3 \
  --context-window-lines 30 \
  --tasks benchmarks/token-diet/tasks.json \
  --out-json benchmarks/token-diet/results.json \
  --out-md benchmarks/token-diet/README.md
```
