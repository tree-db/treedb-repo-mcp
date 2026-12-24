# TreeDB Code Review — Empirical Results & Iteration Findings

Consolidated measurements from the TreeDB code-review evaluation and optimization waves (`#428`, `#536`, `#556`, `#560`). Every table below is drawn from verified runs recorded in those trackers; negative results, failed gates, and scope caveats are preserved alongside wins.

See **[`README.md`](README.md)** for reproduction commands and harness flags, and **[`docs/code-review.md`](../../docs/code-review.md)** for the full reviewer architecture.

---

## Headline Takeaways Across Iterations

1. **Repo-aware inspection slashes Clean-PR false positives (`50%–70% → 10%` on Wave 2 `arm2`/`arm3`, `20%` on vanilla `arm1`; `0%` on separate targeted Wave 5 & `#556` runs):** On the ten-control zero-contamination 2026 suite (`fresh_and_clean_n20.json`, `claude-sonnet-5-5`), diff-only review (`arm0`) flagged `50%–70%` of clean PRs, vanilla repo-aware `arm1` flagged `20%` (`2/10`), and TreeDB-configured `arm2`/`arm3` flagged `10%` (`1/10`)—with `0.0` organic MCP calls/PR because Claude deferred MCP tools behind `ToolSearch` (`1.4–1.6` local calls), so that ten-control drop compares configurations rather than isolating MCP context calls. Separately, targeted Wave 5 (`arm4_treedb_review_v2` calling `review_context`) and `#556` clean-control repeats held `0%` FP.
2. **`review_context` + batched caller fetch eliminates 31–43 round-trips (`279.4×–6,987.7×` smaller payload, `52.0–253.1 ms` p50):** Trajectory forensics on pre-Wave-3 `--profile=code` showed `agy` issuing 31–43 sequential MCP calls per PR (triggering timeouts). Collapsing diff hunks, AST deltas, untouched callers, untouched tests, and drift-checked memories into `review_context` (paired with a batched `get_file_context` caller-source fetch when caller spans are present) and `<8.5 KB` `--profile=review` cut payloads `5.5×–21.8×` vs. legacy TreeDB and `279.4×–6,987.7×` vs. `git diff`/`git grep` + full-file reads, with `0` drift failures.
3. **Stronger context lifts older and cheaper models—not only frontier models:** Across 5 live `tree-db/*` PRs, older `gpt-6.2-sol (medium)` with TreeDB reported **14 verified findings (`100%` precision, `0` FP; recall not measured in this 5-PR comparison)** vs. hosted GitHub Codex’s `4` exact-head findings (`9` across pushes) and CodeRabbit’s `7` exact-head threads (`32` across pushes, `78%` Minor nits). Across sibling repositories, all 5 TreeDB configs caught a `HIGH` sandbox-bypass security bug on `tree-db/treedb-site#152` missed by both hosted Codex and CodeRabbit.
4. **In agentic reviews, turn count × growing prefix cache drives real USD—and visibility ≠ recall:** Billed-USD forensics on `tree-db/treedb#490` (`#556` / `#560`) proved that shrinking initial tool output alone has limited leverage (`5.5%` of cached reads), while the last 8 turns accounted for `33.1%` of cached tokens. Shipping `review_context(view="evidence")` alone **failed** the `#560` gate (`1d4846a`) because the model never invoked it; adding explicit Turn-1 parallel `outline+evidence` (Phase A `#588`) cut aggregate requests **`-33.3%`**, cached input **`-37.9%`**, and billed USD **`-39.7%`** (`100%` verified, `0` spills) while preserving `2/2` required defects. Phase B (`#590`/`#592`) 3× cold repeats cut `#490` mean requests **`-34.2%`** and cached input **`-43.0%`**, and separate Turn-0 `<treedb-review-dossier>` pre-gather (`#634` / `#724`, `PREGATHER=1`) lifted `mistral-5-nano (low)` recall on `#490` from `1/3` to `3/3` defects at `$0.0382`.
5. **Sharding small/medium PRs backfires on cost (`2.6×–3.7×` costlier):** Running 3 parallel shards (`review_sharded.py`) on 4–7 file PRs multiplied cold-prefix cost and cross-file caller lookups (`$0.065–$0.078` vs. `$0.025–$0.038` single-pass with Turn-0 dossier), so sharding was kept strictly opt-in for very large PRs.

---

## 1. Track 3 — Deterministic PR-Review Systems Benchmark (Wave 5, `v0.20.0`)

Measured on `host185` NVMe (`5` iterations, `4` concurrent PR overlays, `0` LLM tokens, `0` drift failures; tracker `#428`). Compares naive `git diff` / `git grep` + full-file caller reads, legacy multi-call TreeDB (`--profile=code`), and single-call `review_context` + batched `get_file_context` (`--profile=review`, `<8.5 KB` tool schema):

| Repository & PR Snapshot | Grep/Read Baseline | Legacy TreeDB Multi-Call | TreeDB `review_context` + Batched Fetch | Payload & Latency Reduction |
| --- | ---: | ---: | ---: | --- |
| `tree-db/treedb-repo-mcp` (`f344aaf..77afdf9`) | `9.81 MB` · `965.3 ms` p50 | `193.3 KB` · `114.5 ms` p50 | **`35.1 KB`** (`8,774` tok) · **`105.6 ms`** p50 | **`279.4×` smaller** (`-99.6%`) · **`9.1×` faster** vs. grep/read (`5.5×` smaller vs. legacy) |
| `grafana/grafana#94942` (`cbe1e7d..f3317b3`) | `26.87 MB` · `3,796.0 ms` p50 | `622.6 KB` · `80.3 ms` p50 | **`28.5 KB`** (`7,129` tok) · **`52.0 ms`** p50 | **`942.4×` smaller** (`-99.9%`) · **`73.0×` faster** vs. grep/read (`21.8×` vs. legacy; 4-PR stress `75.4 ms` p50) |
| `sentry/sentry-greptile#1` (`7461867..8ab8814`) | `217.66 MB` · `22,357.6 ms` p50 | `186.7 KB` · `84.4 ms` p50 | **`31.1 KB`** (`7,788` tok) · **`253.1 ms`** p50 | **`6,987.7×` smaller** (`-100.0%`) · **`88.3×` faster** vs. grep/read (`6.0×` vs. legacy) |

*Caveat:* One-time cold base indexing takes `4.1 s` (`treedb-repo-mcp`) to `48.5 s` (`sentry`) and is amortized across every subsequent push on that repository.

---

## 2. Live 5-PR Model & Reasoning-Effort Ablation vs. Hosted Codex & CodeRabbit

Measured across 5 live `tree-db/*` PR commits (`#256`, `#247`, `#480`, `#478`, `#152`) on `host185` using identical `review_context` + `--profile=review` against hosted GitHub Codex and CodeRabbit running on the same PRs:

| Reviewer & Model / Effort | Completed | Verified Findings / Threads | Precision | `HIGH` Bugs | Median Time | Mean In / Out Tokens |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| **TreeDB + `gpt-6.3-astra (medium)`** *(fast default)* | `5/5` | **`10 / 10`** | **`100%`** | **`4`** | **`78.7 s`** | `442k / 1,775` |
| **TreeDB + `gpt-6.2-sol (medium)`** | `5/5` | **`14 / 14`** | **`100%`** | `1` | `133.1 s` | `1,402k / 4,549` |
| **TreeDB + `gpt-6.2-sol (xhigh)`** *(deep audit)* | `5/5` | **`19 / 19`** | **`100%`** | `2` | `289.7 s` | `2,028k / 11,137` |
| TreeDB + `gpt-6-luna (high)` | `5/5` | `4 / 5` | `80%` *(1 out-of-diff FP on `#480`)* | `1` | `44.4 s` | `308k / 1,553` |
| TreeDB + `gpt-6-luna (max)` | `4/5` *(1 timeout @ 600s on `#480`)* | `10 / 10` *(4 PRs)* | `100%` *(4 PRs)* | `2` | `406.7 s` | `948k / 20,659` |
| Hosted GitHub Codex *(no TreeDB)* | `5/5` | `4` exact-head (`9` all pushes) | `100%` | `0` | `~60–120 s` | hosted |
| Hosted CodeRabbit *(no TreeDB)* | `5/5` | `7` exact-head (`32` all pushes; `78%` Minor, `7` Major+) | Not reported | `1` (`7` Major+ all) | `~120–240 s` | hosted |

- **Notable cross-repo catch (`tree-db/treedb-site#152`):** All 5 TreeDB model/effort configs caught a `HIGH` security bug in copyable `[auto_review]` config (`src/content/use-cases-examples.ts:37`) by inspecting `codexHarness.BuildCommand` in sibling repo `tree-db/treedb-repo-mcp@88cb1c6` and proving that `--dangerously-bypass-approvals-and-sandbox` disabled the default `-s read-only` sandbox (`47.8 s`, `0` drift). Both hosted Codex and CodeRabbit missed it.
- **Scope & caveats:** Small live cohort (`n=5` org PRs); counts measure verified posted findings (precision, not a fixed ground-truth recall denominator). Hosted Codex and CodeRabbit report exact-head threads alongside all-push totals.

---

## 3. Wave 2 Multi-Harness Baselines & Wave 5 Verification (`#428`)

Pre-Wave-3 baseline (`treedb-repo-mcp@910b6502`, before `review_context` and `--profile=review`), scored with cross-family dual-model judging (`agy gemini-4-carbon-low` × `claude-sonnet-5-5`, **Cohen's κ = `0.815–1.000`** across every cell, grounded citations `98.7%–100.0%`):

### A. Martian Offline Pilot (`martian_n20_pilot.json`, `N=20` Multi-Language PRs × 4 Arms)

| Harness & Arm | OK/N | Strict P / R / F1 / F0.5 (Claude judge) | Core P / R / F1 | Dual-Judge κ (Strict / Core) | Mean Tok/PR | Med Wall | Mean MCP / Local Calls |
| --- | ---: | --- | --- | --- | ---: | ---: | ---: |
| `claude-sonnet-5-5` · `arm0_diff_only` | `20/20` | `0.476 / 0.595 / 0.529 / 0.496` | `0.446 / 0.628 / 0.522` | `0.902 / 0.827` | `17,788` | `11.4 s` | `0.0 / 0.0` |
| `claude-sonnet-5-5` · `arm1_vanilla_agent` | `20/20` | `0.673 / 0.417 / 0.515 / 0.599` | `0.656 / 0.465 / 0.544` | `0.951 / 0.953` | `57,790` | `13.9 s` | `0.0 / 0.9` |
| `claude-sonnet-5-5` · `arm2_treedb_base` | `20/20` | `0.627 / 0.500 / 0.556 / 0.597` | `0.597 / 0.535 / 0.564` | `0.976 / 0.906` | `42,655` | `13.3 s` | `0.0 / 0.4` |
| `claude-sonnet-5-5` · `arm3_treedb_skill` | `20/20` | `0.660 / 0.393 / 0.493 / 0.581` | `0.623 / 0.442 / 0.517` | `0.950 / 1.000` | `52,129` | `14.4 s` | `0.0 / 0.7` |
| `agy gemini-4-carbon-low` · `arm0_diff_only` | `19/20` | `0.489 / 0.568 / 0.526 / 0.503` | `0.457 / 0.578 / 0.511` | `0.823 / 0.901` | `17,930` | `16.9 s` | `0.0 / 0.0` |
| `agy gemini-4-carbon-low` · `arm1_vanilla_agent` | `17/20` | `0.512 / 0.587 / 0.547 / 0.525` | `0.495 / 0.610 / 0.546` | `0.862 / 0.918` | `135,965` | `144.2 s` | `0.0 / 54.5` |
| `agy gemini-4-carbon-low` · `arm2_treedb_base` | `16/20` | `0.505 / 0.667 / 0.575 / 0.531` | `0.455 / 0.634 / 0.529` | `0.903 / 0.879` | `137,752` | `151.0 s` | `3.6 / 52.8` |
| `agy gemini-4-carbon-low` · `arm3_treedb_skill` | `14/20` | `0.526 / 0.615 / 0.567 / 0.542` | `0.500 / 0.612 / 0.550` | `0.903 / 0.969` | `158,864` | `194.9 s` | `31.4 / 15.6` |

### B. Fresh 2026 Zero-Contamination Bugs + Clean Controls (`fresh_and_clean_n20.json`, `10` Bug + `10` Clean, `claude-sonnet-5-5`)

| Arm | OK/N | Strict P / R / F1 / F0.5 | Clean-PR FP (Strict / Core) | Dual-Judge κ (Strict / Core) | Mean Tok/PR | Mean MCP / Local Calls |
| --- | ---: | --- | --- | --- | ---: | ---: |
| `arm0_diff_only` | `20/20` | `0.182 / 0.286 / 0.222 / 0.196` | `50% (5/10)` / `70% (7/10)` | `1.000 / 0.815` | `26,861` | `0.0 / 0.0` |
| `arm1_vanilla_agent` | `20/20` | `0.182 / 0.143 / 0.160 / 0.172` | `20% (2/10)` / `20% (2/10)` | `1.000 / 1.000` | `131,380` | `0.0 / 2.1` |
| `arm2_treedb_base` | `20/20` | `0.333 / 0.214 / 0.261 / 0.300` | **`10% (1/10)` / `10% (1/10)`** | `1.000 / 1.000` | `104,826` | `0.0 / 1.6` |
| `arm3_treedb_skill` | `20/20` | `0.286 / 0.143 / 0.191 / 0.238` | **`10% (1/10)` / `10% (1/10)`** | `1.000 / 1.000` | `95,414` | `0.0 / 1.4` |

*(Note: Pre-Wave-3 `claude-sonnet-5-5` had `0.0` organic MCP calls/PR because MCP tools were deferred behind `ToolSearch`; the `50%–70% → 10%` Clean-PR FP drop reflects repo-aware local inspection vs. diff-only `arm0` and directly motivated Wave 3 `--profile=review` + `review_context`.)*

### C. What Wave 2 Trajectory Forensics Directly Fixed in Wave 3 → Wave 5
1. **Multi-call MCP churn (`agy`):** `arm3_treedb_skill` cut local file reads `3.5×` (`54.5 → 15.6`/PR) and achieved highest `F0.5` (`0.542`), while `arm2` lifted recall `+8.0 pts` (`0.587 → 0.667`). However, without single-call `review_context`, `agy` executed `31.4` sequential MCP calls/PR, driving timeouts (`3 → 6`).
2. **Deferred `ToolSearch` non-adoption (`claude`):** Under default Claude Code CLI settings, MCP tools were deferred behind `ToolSearch`, yielding `0.0` organic MCP calls/PR in `arm2`/`arm3`—motivating `--profile=review` (`<8.5 KB`) and explicit first-step skill guidance.
3. **Wave 5 targeted `arm4_treedb_review_v2` verification (`codex-alpha` / `gpt-6.3-astra medium`):**
   - `martian__grafana__grafana__79265`: **4/4** 100%-grounded real bugs in `55.8 s` (`4` MCP calls, `review_context` first, `3` local calls).
   - `clean_ctrl__treedb-repo-mcp__414`: **0 findings** (`0%` clean-PR FP) in `31.1 s` (`2` MCP calls, `1` local call).

---

## 4. Matched Billed-USD, Prefix-Cache & Turn-Count Forensics (`#556` / `#560`)

Controlled paired evaluations on pinned historical `tree-db/treedb#490` (`86fb69be..86c803e7`, 5 files, 1,389 added lines; 2 required low-effort defects: `recoverable_user_root_options` at `vacuum_online.go:2554` and `mixed_encoding_downgrade` at `vacuum_online.go:3428-3442`) plus independently adjudicated clean control `tree-db/treedb-repo-mcp#414` (`7729cbff..16e3b783`), scored strictly via [`review_cost.py`](review_cost.py) and [`review_turns.py`](review_turns.py) with exact provider USD totals (zero local estimates).

### A. Prefix-Cache Attribution on Historical Baseline (`deepseek/deepseek-v4.1-flash-1214 low`, `#490`)
- Baseline used `38` billed requests, `3,814,912` cached input tokens (`100,392`/req), `180,990` uncached input, `61,328` reasoning, `7,467` other output (`$0.05706` billed USD).
- The **last 8 requests alone** read `1,262,080` cached tokens (`33.1%` of total).
- Under append-only prefix growth, approximate cached-token shares were: file reads & framing `27.9%`, prior model outputs `26.9%`, initial prompt & tools `23.6%`, searches `16.2%`, and initial `review_context` only **`5.5%`**.
- **Lesson:** Shrinking the initial `review_context` payload alone cannot materially reduce billed review cost unless it also **reduces downstream exploration turns** while preserving stable prompt prefixes.

### B. Strict Gate Progression (Including Failed Candidates)

| Iteration & Commit | Aggregate Req (`#490` + `#414`) | Aggregate Cached Input | Aggregate Billed USD | Verified MCP / Spills | Gate Verdict & Key Lesson |
| --- | ---: | ---: | ---: | ---: | --- |
| Baseline (`2720ec6` + `pi-treedb@0.3.1`) | `48` | `4,018,048` | `$0.06443` | `64/64` · `3` spills | Reference (`#490` 2/2 required, `#414` 0 FP) |
| `#561` (`08b858e5`, outline + reuse only) | `31` (`23+8`) | `1,695,232` (`-57.8%`) | `$0.02457` (`-61.9%`) | `50/52` · `0` spills | **FAIL (held):** Missed `mixed_encoding_downgrade` even though lines `3140–3500` were visible; 2 malformed range calls on `#414`. Across 3 `#490` repeats, 0/3 retained both defects. Proved **visibility ≠ recall**. |
| Phase 2 (`1d4846a`, added `view="evidence"`) | `37` (`28+9`) | `2,447,488` (`-39.1%`) | `$0.03585` (`-44.4%`) | `83/84` · `0` spills | **FAIL (held):** 0 malformed ranges & 0 spills, but `#490` missed `recoverable_user_root_options` because the model only called `view="outline"` and **never invoked `view="evidence"`**. Proved **tool existence ≠ activation**. |
| **Phase A (`#588` @ `300a998`, Turn-1 parallel `outline+evidence`)** | **`32`** (`-33.3%`) | **`2,495,232`** (`-37.9%`) | **`$0.03885`** (`-39.7%`) | **`70/70` (`100%`) · `0` spills** | **PASS (`review_cost.py` exit `0`):** Both runs invoked `['outline', 'evidence']`; `#490` caught **2/2** required defects (`0` FP); `#414` clean (`5` reqs, `19s`). `88%` of cache savings came from turn reduction. |
| **Phase B (`#590`/`#592` @ `3b0053f`, 3× cold, `deepseek-v3.2 low`)** | `34.7` pair (`-27.8%`) · `#490` **`25.0`** (`-34.2%`) | `2,407,247` pair (`-40.1%`) · `#490` **`2,172,928`** (`-43.0%`) | `$0.05683` pair (`-11.8%`; `#490` route swing `$0.0266–$0.0648`) | `152/160` (`#490` `104/104`, `#414` `48/56`) · `0` spills | `6/6` invoked `['outline', 'evidence']`, `0` FP (`#414` 3/3 clean; 8 local range-key validator catches), `2/3` full-pair recall on `#490` (**`3/4`** consecutive incl. Phase A, vs. `0/3` pre-Phase A). |

### C. Turn-0 Pre-Gather (`PREGATHER=1`) vs. `PREGATHER=0` vs. 3-Shard Parallel (`#634` / `#724`)

Evaluated across `base_sha`-indexed `#414` (clean), `#490` (hard bug + `#495` convergence), and unseen `#416` (2 golden bugs) with `0` spills across all runs:

- **`PREGATHER=1` (Turn-0 deduplicated `<treedb-review-dossier>` + `#610–#619` outline signals) — Winner / Default:**
  - `mistralai/mistral-5-nano (low)`: `#414` **`21 s` / `5` reqs / `95k` cache / `$0.00306`** (clean, `0` err); `#490` **`225 s` / `35` reqs / `3.73M` cache / `$0.03818`** (**`3/3` real defects**: `3276` + `3428` + `2554`, vs. `PREGATHER=0` `1` defect at `$0.04471` / `258 s`); `#416` `$0.02155` (`0` err, `2/2` golden + flush bug across repeats).
  - `deepseek/deepseek-v4.1-flash-1214 (low)`: `#414` **`17 s` / `5` reqs / `$0.00868`** (clean); `#416` **`76 s` / `17` reqs / `$0.01047`** (`0` err); `#490` completed in `218 s` / `632k` cache with real non-convergence defect (`3271`) vs. `PREGATHER=0` `300 s` timeout.
  - `(openai-codex) gpt-6.3-astra (low)`: `#490` **`38 s` / `6` reqs / `107k` cache**; `#416` **`16 s` / `3` reqs / `33k` cache** (`0` err).
- **3-Shard Parallel (`review_sharded.py`) — Opt-In Only (Negative Result on 4–7 File PRs):**
  - Cost **`2.6×–3.7×` more** (`$0.06533`–`$0.07833` on `#490`) due to 3× cold-prefix duplication and repeated cross-file caller traversal. Retained strictly as opt-in for large multi-file PRs.

---

## 5. Production Dogfooding & Open Evaluation Scope

- **Continuous org dogfooding (`github.com/tree-db/*`):** `treedb-repo-mcp` runs continuous `[auto_review]` across `github.com/tree-db/*` (`pi` harness + `gpt-6.2-sol @ medium` with Turn-0 `<treedb-review-dossier>`, GitHub App auth, HMAC webhooks, and `traces-db` span correlation) alongside hosted Codex and CodeRabbit.
- **Explicitly not yet published (honest gaps):**
  - **Gen-2 multi-pass (`arm6_layered_ci_complement` / `arm7_with_go_vet`) live scorecard on `qualify_n8.json`:** All 15 Gen-2 implementation PRs (`#537`–`#551`) and the quota-bounded qualification harness (`#545`, `#631`, `#639`) are merged on `main`, while a full live `arm4` vs. `arm6`/`arm7` qualification sweep (and `#630` separate Pass 2/3 persisted stage scoring) has not yet been published.
  - **Full `N=50` Martian offline & `N=15` memory-drift sweep:** Manifests and harnesses are checked in and validated (`prepare_corpus.py --validate-manifests`), with Wave 2 `N=20` pilot and targeted Wave 5 runs published above; a full `N=50` sweep remains future budget-gated work.
