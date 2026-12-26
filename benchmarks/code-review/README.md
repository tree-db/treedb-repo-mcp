# TreeDB Code Review Benchmark Suite (`benchmarks/code-review/`)

Reproducible, 3-track evaluation framework measuring how `treedb-repo-mcp` improves agentic PR code review precision, recall, cross-file bug detection, false-positive control, token cost, and infrastructure latency.

- **Measured results, billed-USD forensics & negative findings:** [`RESULTS.md`](RESULTS.md)
- **Full reviewer architecture & setup guide:** [`docs/code-review.md`](../../docs/code-review.md)

## 3 Complementary Tracks

1. **Track 1 — Real-World PR Corpora (Zero-Leakage Pinned, `prepare_corpus.py`):**
   - **Martian Code Review Bench Offline (`withmartian/code-review-benchmark`, MIT):** `50` real PRs (`173` human-verified golden comments with `severity` and `category`) across **Grafana (Go)**, **Sentry (Python)**, **Cal.com (TypeScript)**, **Keycloak (Java)**, and **Discourse (Ruby)** — stratified `N=20` pilot (`manifests/martian_n20_pilot.json`) and full `N=50` (`manifests/martian_n50_full.json`).
   - **Fresh Post-Cutoff + Clean Controls (`manifests/fresh_and_clean_n20.json`):** `10` recent real PRs with verified cross-file/concurrency/contract bugs + `10` verified clean/benign control PRs to measure **Clean-PR False-Positive Rate**.
   - **Memory & `[STALE CODE]` Drift Suite (`manifests/memory_drift_n15.json`):** `15` PRs seeded with genuine pre-PR architectural invariants plus `10` intentionally outdated rules whose `linked_paths` changed prior to `head_sha` to measure stale-rule false-positive resistance against static `CLAUDE.md` rules.
   - **Zero-leakage enforcement:** `prepare_corpus.py --prepare-repos` runs `validate_zero_leakage` on each prepared checkout, and `run_review_eval.py` creates per-trial shallow exact-SHA cutoff repositories (`--depth=1` on `base_sha`/`head_sha` only) with `treedb-repo-mcp --no-github` so post-cutoff commits and PR review threads are excluded.

2. **Track 2 — Controlled Factorial Arms & Dual-Model Judging (`run_review_eval.py`, `judge.py`):**
   - **`arm0_diff_only`:** PR diff + title only (no repo tools).
   - **`arm1_vanilla_agent`:** Read-only coding agent with `git`/`grep`/`read_file` only.
   - **`arm2_treedb_base`:** `treedb-repo-mcp` (`--profile=code`, `ref=<head_sha>` via `--treedb-bin`), no review skill.
   - **`arm3_treedb_skill`:** `treedb-repo-mcp` (`--profile=code`, `ref=<head_sha>` via `--treedb-bin`) + concise code-review skill.
   - **`arm4_treedb_review_v2`:** Upgraded `treedb-repo-mcp` (`--profile=review` + `review_context` + `changed_paths` `memory_pack`) + `treedb-code-review` skill.
   - **`arm5_review_memory` vs `arm5_static_claude_md`:** Paired controlled ablation where BOTH arms run identical Wave 3 `treedb-repo-mcp` (`--profile=review`) + review skill, differing ONLY in whether repo rules come from TreeDB code-linked `[STALE CODE]` memory (`arm5_review_memory`) or static `CLAUDE.md` prompt text (`arm5_static_claude_md`).
   - Scored with Martian-compatible candidate deduplication, deterministic citation verification at `head_sha`, and dual-model LLM judging (`agy` + `claude`) across `Strict`, `Core`, and `All` profiles with Cohen's kappa agreement.

3. **Track 3 — Deterministic PR-Review Systems Benchmark (`run_systems_bench.py`):**
   - Zero-variance latency (`p50`/`p95` ms), review-context byte/token-diet vs. naive `git diff`/`git grep` + full-file caller reads, fail-closed `drift == false` assertions, and 10-concurrent-PR single-daemon RSS stress.

## Prerequisites & Capability Gates
- **Corpus manifests & systems benchmark:** Full reproduction requires `prepare_corpus.py`, `manifests/*.json` (Wave 1A, `#429`), and `run_systems_bench.py` (Wave 1B, `#430`) alongside `run_review_eval.py` and `judge.py` (Wave 1C, `#431`).
- **Pre-Wave-3 vs Wave 3+ server arms:** `arm0_diff_only`, `arm1_vanilla_agent`, `arm2_treedb_base`, and `arm3_treedb_skill` run against any `treedb-repo-mcp` binary (`--profile=code`). `arm4_treedb_review_v2`, `arm5_review_memory`, and `arm5_static_claude_md` require a Wave 3A/3B (`#433`/`#434`) binary exposing `review_context` and `--profile=review` — `run_review_eval.py` probes the daemon at startup and fails fast if absent, and `--resume` validates the `--treedb-bin` fingerprint so cached trials from an older binary are never silently reused.

## Reproduction

```sh
# 1. Run unit tests (and validate manifests once Wave 1A #429 is present)
python3 -m unittest discover -s benchmarks/code-review -p 'test_*.py' -v
python3 benchmarks/code-review/prepare_corpus.py --validate-manifests

# 2. Provision pinned base/head checkouts locally (requires Wave 1A #429)
python3 benchmarks/code-review/prepare_corpus.py \
  --prepare-repos \
  --manifest benchmarks/code-review/manifests/martian_n20_pilot.json \
  --repos-dir /tmp/treedb_code_review_repos

# 3. Run deterministic PR-review systems benchmark (requires Wave 1B #430)
python3 benchmarks/code-review/run_systems_bench.py \
  --self-test \
  --treedb-bin /path/to/treedb-repo-mcp

# 4. Run multi-arm LLM evaluation (arm0..arm3 on current binary; arm4..arm5 on Wave 3+ binary) and dual-model scoring
python3 benchmarks/code-review/run_review_eval.py \
  --manifest benchmarks/code-review/manifests/martian_n20_pilot.json \
  --repos-dir /tmp/treedb_code_review_repos \
  --treedb-bin /path/to/treedb-repo-mcp \
  --backend agy \
  --model gemini-4-carbon-medium \
  --arms arm0_diff_only,arm1_vanilla_agent,arm2_treedb_base,arm3_treedb_skill \
  --concurrency 2 --resume \
  --out /tmp/code_review_pilot_raw.json

python3 benchmarks/code-review/judge.py \
  --input /tmp/code_review_pilot_raw.json \
  --judge-backends agy,claude \
  --judge-models agy=gemini-4-carbon-medium,claude=claude-sonnet-5-5 \
  --out /tmp/code_review_pilot_scored.json
```

## Honest Methodology Caveats
- Static public benchmarks (Martian offline) can overlap model training corpora; we pair them with `fresh_and_clean_n20.json` (post-cutoff PRs + clean controls) as a generalization check and false-positive discipline test alongside the public benchmark.
- Clean control PRs are scored separately in **Clean-PR False-Positive Rate** so bug-PR precision does not shift artificially with control-PR ratio.
- Ruby (Discourse) relies primarily on TreeDB lexical/phrase search rather than full AST call graphs; language breakdowns can be derived by grouping `per_task` entries in `judge.py` output by repository/language alongside aggregate scores.

## Matched Pi review costs

Run the offline scorecard against sanitized JSON arrays. It makes no model calls.

```sh
python3 -m unittest discover -s benchmarks/code-review -p 'test*cost*.py'
python3 benchmarks/code-review/review_cost.py baseline.json
python3 benchmarks/code-review/review_cost.py baseline.json candidate.json
```

For #556 use DeepSeek low only. Pair the original TreeDB #490 diff with a separately adjudicated clean control in both arms. Freeze the exact diff, provider, model, effort, tool set, cache policy and repeat index before collecting receipts. Use fresh sessions and the same trusted metadata and untrusted content. Record any skill, server, adapter or completeness-marker change. Verify the pinned head and base and check each cited path and line outside the model. Keep raw prompts, private traces and credentials outside the repository.

Configure the Pi adapter as in [the package README](../../packages/pi-treedb/README.md) with an isolated agent directory and only the review-profile MCP tools. Set REUSE=0 for the baseline and REUSE=1 for the candidate. Point REVIEW_AGENT_DIR at the isolated directory containing mcp.json. Supply the matching skill and review prompt on stdin. For example, with PI_ADAPTER pointing at the package directory:

```sh
PI_CODING_AGENT_DIR="${REVIEW_AGENT_DIR:?}" TREEDB_REVIEW_REUSE="${REUSE:?}" \
  TREEDB_PI_AUTO_MEMORY=0 TREEDB_PI_AUTO_PRESENCE=0 TREEDB_PI_PUSH=0 \
  pi -p --mode json -e "$PI_ADAPTER" --provider openrouter --model deepseek/deepseek-v4.1-flash-1214 \
  --thinking low --no-session --no-context-files --no-prompt-templates --no-builtin-tools \
  --tools 'mcp__treedb__get_file_context,mcp__treedb__search_code,mcp__treedb__find_symbol,mcp__treedb__code_graph,mcp__treedb__review_context,mcp__treedb__phrase_search' <prompt
```

Each row describes one completed, manually verified run. See [the test fixture](test_review_cost.py) for a complete pair.

- Match on repo, case, head and base (full hashes), diff_sha256, provider, model, effort, cache policy and repeat. Supply server, adapter, skill and a unique evidence reference such as a digest of the run log.
- Count calls, verified successful MCP calls, source_reads with actual visible source, overflows, model requests and billed_requests. Set review_verified only after checking the review snapshot. Reject errors, drift, missing charges or incomplete reviews before scoring.
- Sum provider USD totals as decimal strings. Sum input (uncached), cache_read, cache_write, reasoning and other_output (total output less reasoning) separately. Set usage_requests to the number of requests with explicit provider counters, positive prompt tokens and positive output tokens. It must match requests. A completed review also needs visible output. Never fill missing usage with zero. Local cost estimates may disagree with the billed total.
- Adjudicate expected, found and false_positives as arrays of stable defect IDs. A clean case has an empty expected array. The `undetected` list reports each missed defect with its full replay key, even if the baseline missed it too or another repeat found it. For #490 the historical low run found the recoverable-root and mixed-encoding issues and missed convergence. Check convergence separately by deterministic regression. Never count that regression as a model finding.

Positive cache savings mean fewer cached input tokens. The decomposition first varies request count at the baseline mean, then mean cached tokens at the candidate request count. These are accounting terms, not causal effects. Check per-cell deltas for shifts to uncached input and reasoning. Passing requires lower aggregate cached and total prompt tokens, at least 25% lower provider spend, no lost findings and no new false positives. A group without both a clean control and a positive baseline detection, or a zero-cache baseline, cannot establish savings. A small matched check does not estimate population recall.

## Turn and cached-token accounting (`review_turns.py`)

`review_turns.py` is a streaming offline CLI that separates model generation requests from tool RPCs/logical calls and computes per-turn elapsed tool union wall time without double counting interleaved calls. It consumes `review_cost.py` (`index`, `totals`, `cache_delta`) as-is for qualifiable receipts and never retains raw prompts, model responses, secrets, or machine paths.

```sh
python3 -m unittest discover -s benchmarks/code-review -p 'test_review_turns.py'
python3 -m unittest discover -s benchmarks/code-review -p 'test*cost*.py'
python3 benchmarks/code-review/review_turns.py --help
python3 benchmarks/code-review/review_turns.py benchmarks/code-review/review_turns_synthetic.jsonl
python3 benchmarks/code-review/review_turns.py --from-pi --run-id local-1 /path/to/pi_events.jsonl
python3 benchmarks/code-review/review_turns.py --import-556 /path/to/sanitized_556.txt
python3 benchmarks/code-review/review_turns.py --bench-streaming
```

### Versioned input format (`treedb.review_turns.v1`)

Each JSONL line is one sanitized record:

- `run_meta`: run identity and scorecard metadata (`run_id`, `case`, `repo`, `head`, `base`, `diff_sha256`, `provider`, `model`, `effort`, `cache`, `repeat`, `clean`, `expected`, `found`, `false_positives`, `evidence`, `server`, `adapter`, `skill`, `review_verified`, optional `count_only`).
- `assistant_turn`: one provider usage record per assistant generation (`request_ordinal`, `timestamp_ms`, `duration_ms`, `stop_reason`, `usage`: `{input, cache_read, cache_write, output, reasoning, provider_usd, pi_estimate_usd, cost_source}`). `other_output = output - reasoning` is computed once. `provider_total` charges are kept separate from `pi_estimate` totals; negative, missing, mismatched, duplicate, `reasoning > output`, zero-cache, or non-`stop` final runs are flagged non-qualifiable while preserving failed-attempt spend in diagnostics.
- `tool_start` / `tool_end`: zero or more tool calls between assistant generations, keyed strictly by `call_id` (and optional `parent_call_id` for nested calls). Tracks `tool_category` (`R`/`G`/`S`/`F`/`P`/`C`/`L`/`B`/`other`), `batch_width`, `logical_calls` vs `rpc_calls`, `bounded`, `is_error`, `spill`, `verified`, `source_read`, and explicit `visible_intervals` (`{path, ref, start_line, end_line}`). Pending tool state is released at each turn boundary for bounded streaming memory.
- Count-only replay (`--import-556`): imports the sanitized per-request counter table from `#556` as diagnostic-only records (`count_only: true`, `qualifiable: false`). Never guesses result pairing or source visibility from ordering, and refuses promotion to `review_cost.py` receipts.

### Example (`review_turns_synthetic.jsonl`)

See [`review_turns_synthetic.jsonl`](review_turns_synthetic.jsonl) for a complete two-request, interleaved multi-tool (`call_a` `[1300, 1500]` + `call_b` `[1350, 1450]` -> `elapsed_tool_union_ms: 200`) fixture that reconciles directly against `review_cost.summarize()`.

## Quota-Bounded Historical Layered Qualification Harness (`qualify_models.py`, #545)

> **Production architecture note (`#954` / `#955`):** The live `[auto_review]` daemon uses one canonical single-pass review architecture (`pipeline_mode = "single"` + `pi` follow-up rounds `confirm` → `cross_file` + Turn-0 `<treedb-review-dossier>`). The offline 2-pass layered evaluation arms (`arm6_layered_ci_complement`, `arm7_with_go_vet`) and `qualify_models.py` below are retained strictly for reproducible historical benchmark comparisons (`#545` / `#954`); the runtime `MultiPassRunner` / `pipeline_mode = "multipass"` orchestrator has been retired.

Evaluate whether any candidate `(model, effort)` is fit for offline layered decomposition and failure-mode / conceptual test audit trials without burning unbounded API credits.

### Compact Pinned Manifest (`manifests/qualify_n8.json`)

- **3 `hard_multifile` PRs** (all pinned with `fix_commit_shas` for zero-leakage validation): `qual_hard__treedb__462` (`tree-db/treedb#462`, F1 rollover fence + F2 read-view fence + `MISSING_TEST_PREDICTED_FAIL` regression test gap at pre-fix `8acf188fab2f`), `fresh_bug__treedb-repo-mcp__416`, and `fresh_bug__treedb-repo-mcp__410`.
- **3 `clean_control` PRs** (`changed_lines >= 20`, empty `golden_comments`): `clean_ctrl__treedb-repo-mcp__414`, `clean_ctrl__treedb-repo-mcp__368`, and `clean_ctrl__treedb__100` (measures Clean-PR FP%).
- **2 `claim_or_test_gap` PRs**: `martian__grafana__grafana__79265` (Go concurrency + error-message mismatch) and `martian__sentry__sentry__80168` (Python abstract API + docstring-vs-code mismatch + test fixture gap).

### Layered Evaluation Arms

In addition to `arm0..arm5` (unchanged), `run_review_eval.py` supports:

- **`arm6_layered_ci_complement`**: `--profile=review` + `review_context` + Pass 1/2 layered review playbook with conceptual test audit (`MISSING_TEST_PREDICTED_FAIL`) and zero test execution. For `claude` layered trials, Bash commands are restricted by `--allowedTools` (omitting test commands); for `codex`/`codex-alpha` and `agy`, the zero-test rule is a **prompt instruction only** because those CLI invocations do not configure a command allowlist.
- **`arm7_with_go_vet`**: `arm6_layered_ci_complement` plus opt-in read-only `go vet ./...` / `StaticAnalyzer` diagnostics (same zero-test enforcement scope as `arm6_layered_ci_complement`).

### Quota Guardrails (`run_review_eval.py`)

- `--max-prs <N>`: hard PR cap (automatically defaults to `8` for `qualify*` manifests; pass an explicit value to override).
- `--max-total-tokens <N>`: stop-before-next-trial token threshold once spent/reserved tokens reach `N` (clamps `--concurrency` to `1`, saves checkpoint, exits with code **`3`**). External CLI backends cannot enforce mid-flight token caps, so an already-launched trial may overshoot before the runner stops.
- `--max-cost-usd <USD>`: approximate fail-closed stop-before-next-trial USD threshold (unknown models fall back to a conservative rate rather than `$0.00`; exits **`3`** on stop). External CLI backends cannot enforce mid-flight USD caps, so an already-launched trial may overshoot before the runner stops.
- `--dry-run`: prints exact planned trials, resume skips, estimated token ceiling, and estimated USD ceiling without creating checkouts, starting daemons, or calling any LLM.
- `--resume`: fingerprint-cached skipping keyed by `(arm, task, backend, model, runner_bin, reasoning_effort, treedb_bin_fp)`. Only `ok=True` results are reused; prior charged failed/timed-out attempts remain counted against resumed quota budgets.

### Workflow

```sh
# 1. Validate all 5 manifests (including qualify_n8.json) and run offline unit tests
python3 benchmarks/code-review/prepare_corpus.py --validate-manifests
python3 -m unittest discover -s benchmarks/code-review -p 'test_qualify_models.py' -v

# 2. Preview exact trial matrix and token/cost ceiling (0 LLM calls)
python3 benchmarks/code-review/qualify_models.py \
  --manifest benchmarks/code-review/manifests/qualify_n8.json \
  --models gpt-6.2-medium,gpt-6.3-astra \
  --efforts low,medium \
  --arms arm6_layered_ci_complement,arm7_with_go_vet \
  --max-total-tokens 400000 --max-cost-usd 10.00 \
  --dry-run

# 3. Preview a single runner invocation (0 LLM calls)
python3 benchmarks/code-review/run_review_eval.py \
  --manifest benchmarks/code-review/manifests/qualify_n8.json \
  --arms arm6_layered_ci_complement \
  --backend codex --model gpt-6.2-medium --reasoning-effort medium \
  --max-prs 8 --max-total-tokens 250000 --max-cost-usd 5.00 \
  --resume --dry-run --out /tmp/qualify_gpt62_med.json

# 4. Prepare checkouts for qualify_n8.json (uses the same --repos-dir as the paid run)
python3 benchmarks/code-review/prepare_corpus.py \
  --prepare-repos \
  --manifest benchmarks/code-review/manifests/qualify_n8.json \
  --repos-dir /tmp/treedb_qualify_repos

# 5. (Optional, paid) Drop --dry-run to execute within the stop-before-next-trial thresholds, then score offline
python3 benchmarks/code-review/run_review_eval.py \
  --manifest benchmarks/code-review/manifests/qualify_n8.json \
  --repos-dir /tmp/treedb_qualify_repos \
  --arms arm6_layered_ci_complement \
  --backend codex --model gpt-6.2-medium --reasoning-effort medium \
  --max-prs 8 --max-total-tokens 250000 --max-cost-usd 5.00 \
  --resume --out /tmp/qualify_gpt62_med.json

python3 benchmarks/code-review/qualify_models.py \
  --manifest benchmarks/code-review/manifests/qualify_n8.json \
  --input /tmp/qualify_gpt62_med.json \
  --out-json /tmp/qualify_scorecard.json \
  --out-md /tmp/qualify_scorecard.md
```

### Pass-Level Classification Thresholds

`qualify_models.py` classifies each `(model, effort)` per pass as `QUALIFIED`, `BORDERLINE`, or `NOT_QUALIFIED` (override via `--thresholds-json`):

- **Pass 1 (Decompose):** `QUALIFIED` requires valid JSON `>= 95%`, layer coverage `>= 85%`, claim coverage `>= 80%`, and mean trial tokens `<= 25,000` (`BORDERLINE` down to `80%` / `60%` / `40,000`, or when structured `pass1` layer/claim telemetry is absent). Because the combined layered prompt does not yet expose independently measured per-pass token counts, `pass1.mean_tokens` is evaluated as a **whole-trial proxy** (`pass1.tokens_basis = "whole_trial_proxy"`).
- **Pass 2 (Audit):** `QUALIFIED` requires cross-file recall `>= 75%` and `MISSING_TEST_PREDICTED_FAIL` / `test_gap` recall `>= 67%` (`BORDERLINE` down to `50%` / `33%`). `pass2.pass2_tokens` sums positive whole-token `pass2.tokens` measurements across trials (so it may be a partial sum when some trials omit or report invalid/zero counts), is reported as `null` when no trial had a positive whole-token measurement, and should be read alongside `pass2.pass2_tokens_measured_trials` to assess coverage (whole-trial usage remains in `budget_summary` only).

### Adding New Models, Effort Levels, or PRs

1. **New model or effort level:** pass it via `--models` / `--efforts` (for `qualify_models.py --dry-run`) and `--model` / `--reasoning-effort` (for `run_review_eval.py`). Nonempty `--reasoning-effort` overrides are supported **only** on `codex` and `codex-alpha` and are rejected on `agy` and `claude` (omit `--reasoning-effort` for model-only runs on those backends). Add the model's `(input_per_1m, output_per_1m)` rate to `DEFAULT_PRICING_PER_1M_TOKENS` in `run_review_eval.py`; otherwise the fail-closed fallback rate (`$15/$60` per 1M) applies automatically.
2. **New qualification PR:** pin exact `base_sha`, `head_sha`, and (for `hard_multifile`) `fix_commit_shas` in `manifests/qualify_n8.json` (keeping `6..8` tasks total, `qual_bucket` in `{"hard_multifile", "clean_control", "claim_or_test_gap"}`, `changed_lines >= 20` on clean controls, positive-integer `expected_layers_total` and `expected_claims_total` values >= 1 on every task set independently of model output as the Pass 1 coverage denominators, and matching `count` / `hard_count` / `clean_count` / `claim_gap_count` / `golden_comments_count`). Re-run `prepare_corpus.py --validate-manifests` and `test_qualify_models.py`.
3. **Custom thresholds:** supply `--thresholds-json path/to/thresholds.json` to `qualify_models.py` without editing code.

