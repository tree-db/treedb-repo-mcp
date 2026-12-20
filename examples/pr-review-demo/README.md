# PR Review Bot Demo Kit (Streamable HTTP MCP `--profile=review`)

Self-contained, vendor-neutral demonstration showing how any automated PR review bot or CI workflow can use `treedb-repo-mcp` over Streamable HTTP (`POST /mcp?profile=review`, `X-TreeDB-Profile: review`) for single-call, diff-aware PR review context:

1. **Single-call diff-aware PR inspection (`review_context(base_ref, ref)`):** Computes exact diff hunks, AST symbol/signature/callee deltas, untouched 1–2 hop downstream callers and test files, and drift-checked memories in ONE MCP call without switching branches or mutating the indexed `main` tree.
2. **Compact read-only review profile (`--profile=review`):** Exposes strictly the compact read-only review toolset (`< 8.5 KB` single-repo / `< 9.0 KB` multi-repo `tools/list`), rejecting write/admin tools such as `memory_retain`.
3. **Architectural drift & review-rule alerts (`[STALE CODE]`):** Deterministically surfaces active memories whose `linked_paths` intersect changed or impacted files and flags `[STALE CODE]` when those files changed between `linked_commit_sha` and `ref`.

## Files in This Kit

| File | Purpose |
| --- | --- |
| [`generate_demo_repo.py`](./generate_demo_repo.py) | Pure Python 3 stdlib generator that creates a synthetic Go git repo (`main` + feature PR modifying `CalculatePricing` in `pricing/pricing.go` with callers in `checkout/checkout.go`, `invoice/invoice.go`, and `api/handler.go`). |
| [`run_pr_review_demo.sh`](./run_pr_review_demo.sh) | 1-command end-to-end demo: builds/uses `treedb-repo-mcp`, starts the Streamable HTTP daemon, seeds a `main`-anchored review rule via `memory_retain` (full profile), queries `review_context(base_ref, ref)` via `POST /mcp?profile=review`, asserts all checks, and prints a Markdown PR review report. |
| [`github-action-example.yml`](./github-action-example.yml) | Drop-in GitHub Actions workflow template calling `review_context` over `POST /mcp?profile=review` on every pull request. |
| [`repos.github-app.example.toml`](./repos.github-app.example.toml) | Recommended `repos.toml` template for daemon auto-review using a dedicated GitHub App (`[github_auth]`) + HMAC-verified `POST /webhooks/github` (`webhook_secret_env`). See [`docs/github-app-and-webhooks.md`](../../docs/github-app-and-webhooks.md). |

## Quickstart

From the repository root:

```sh
./examples/pr-review-demo/run_pr_review_demo.sh
```

Or pass an existing `treedb-repo-mcp` binary (or set `TREEDB_BIN`):

```sh
./examples/pr-review-demo/run_pr_review_demo.sh --bin /path/to/treedb-repo-mcp
```

Set `KEEP_DEMO_DIR=1` to inspect the temporary git repo, TreeDB data directory, and `mcp.log` after exit.

## How the PR Review Loop Works

```text
PR opened / updated (head = <pr_sha>, base = <base_sha>)
   │
   └─► POST /mcp?profile=review  review_context(base_ref=<base_sha>, ref=<pr_sha>, depth=2)
         ├─► changed_symbols: CalculatePricing (added_callees: NormalizeSeatCount)
         ├─► impact.untouched_callers: invoice/invoice.go, api/handler.go
         └─► memories: Pricing Rounding & Invoice Parity Invariant [STALE CODE]
```

## GitHub Actions Integration

See [`github-action-example.yml`](./github-action-example.yml) for a drop-in `.github/workflows/pr-review-bot.yml` workflow that queries `review_context` over Streamable HTTP (`?profile=review`) on every pull request `opened` / `synchronize` event.
