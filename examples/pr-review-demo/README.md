# PR Review Bot Demo Kit (Streamable HTTP MCP)

Self-contained, vendor-neutral demonstration showing how any automated PR review bot or CI workflow can use `treedb-repo-mcp` over Streamable HTTP (`POST /mcp`) for:

1. **Commit-exact PR inspection (`ref="<pr_sha>"`):** Inspect the exact symbol definition on a PR head commit without checking out the PR branch or mutating the indexed `main` tree.
2. **AST blast-radius analysis (`code_graph`, `mode="blast_radius"`):** Surface 1-hop and 2-hop downstream callers across the repository, highlighting untouched files that may break when a shared function changes.
3. **Architectural drift & review-rule alerts (`memory_pack` + `[STALE CODE]`):** Automatically flag when a PR modifies files referenced by `linked_paths` on a retained architectural invariant or review rule.

## Files in This Kit

| File | Purpose |
| --- | --- |
| [`generate_demo_repo.py`](./generate_demo_repo.py) | Pure Python 3 stdlib generator that creates a synthetic Go git repo (`main` + feature PR modifying `CalculatePricing` in `pricing/pricing.go` with callers in `checkout/checkout.go`, `invoice/invoice.go`, and `api/handler.go`). |
| [`run_pr_review_demo.sh`](./run_pr_review_demo.sh) | 1-command end-to-end demo: builds/uses `treedb-repo-mcp`, starts the Streamable HTTP daemon, seeds a `main`-anchored review rule via `memory_retain`, runs `find_symbol` + `code_graph` + `memory_pack` at `ref=<pr_sha>`, asserts all checks, and prints a Markdown PR review comment. |
| [`github-action-example.yml`](./github-action-example.yml) | Drop-in GitHub Actions workflow template for integrating `treedb-repo-mcp` Streamable HTTP checks into any repository's PR pipeline. |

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
   ├─► POST /mcp  find_symbol(name="CalculatePricing", defs_only=true, include_body=true, ref=<pr_sha>)
   │     └─► Returns exact PR-head AST definition & body without switching branches
   │
   ├─► POST /mcp  code_graph(symbol="CalculatePricing", mode="blast_radius", depth=2, include_tests=false, ref=<pr_sha>)
   │     └─► Returns downstream callers (checkout/checkout.go, invoice/invoice.go, api/handler.go)
   │         and flags untouched callers not updated in the PR diff
   │
   └─► POST /mcp  memory_pack(query="...", ref=<pr_sha>, max_tokens=1500)
         └─► Surfaces retained architectural invariants + [STALE CODE] drift warnings
             when pricing/pricing.go changed since linked_commit_sha
```

## Sample Output

```markdown
## Automated PR Review Report (treedb-repo-mcp)

- **Branch:** `feat/tiered-pricing-rounding` (`<pr_sha>` vs base `<base_sha>`)
- **Inspected Symbol:** `CalculatePricing` (`pricing/pricing.go`)

### 1. Commit-Exact Symbol Inspection (`find_symbol`, `ref=<pr_sha>`)
- Verified `CalculatePricing` definition at `pricing/pricing.go:16` on commit `<pr_sha>`.
- Detected PR-specific changes inside function body (`NormalizeSeatCount` + floor-division discount calculation).

### 2. Downstream Blast Radius (`code_graph`, `mode=blast_radius`, `depth=2`)
- **Impacted Caller Files (3):** `api/handler.go`, `checkout/checkout.go`, `invoice/invoice.go`
- **Review Alert (Untouched Downstream Callers):** `api/handler.go`, `invoice/invoice.go` were not updated in this PR.

### 3. Architectural Invariants & Drift Alerts (`memory_pack`, `ref=<pr_sha>`)
- **Pricing Rounding & Invoice Parity Invariant** **[STALE CODE]**: CalculatePricing in pricing/pricing.go MUST preserve half-up integer cent rounding parity between checkout quotes (checkout/checkout.go) and monthly invoices (invoice/invoice.go).
```

## GitHub Actions Integration

See [`github-action-example.yml`](./github-action-example.yml) for a drop-in `.github/workflows/pr-review-bot.yml` workflow that queries `treedb-repo-mcp` over Streamable HTTP on every pull request `opened` / `synchronize` event using `ref="${{ github.event.pull_request.head.sha }}"`.
