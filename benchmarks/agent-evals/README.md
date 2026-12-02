# Realistic LLM-in-the-Loop Agent Evaluations (`ORCA-Bench`, `SWE-bench Verified`, & `Token-Diet v2`)

End-to-end LLM-in-the-loop coding and SRE agent evaluations measuring **`treedb-repo-mcp` (`0.9.0`)** with exact API token accounting (no synthetic `len/4` estimates), Harbor ATIF-v1.6 trajectory logging, and incremental `--resume` caching.

Raw machine-readable results: [`results.json`](results.json) · Runner: [`run_agent_evals.py`](run_agent_evals.py) · Harbor DinD adapter: [`harbor_adapter/treedb_harbor_agent.py`](harbor_adapter/treedb_harbor_agent.py) · 3-Model × 4-Suite `--code-only` (`N=20`) scorecards: [`fast5/README.md`](fast5/README.md).

## Experimental Arms

- **`arm0` (Vanilla Grep/Read Baseline):** Standard filesystem/git tools (`list_dir`, `grep_search`, `read_file`, `git_log`) only. No TreeDB MCP, no skill.
- **`arm2` (Preloaded TreeDB MCP, No Skill):** Same tools + live local `treedb-repo-mcp` Streamable HTTP MCP (`search_code`, `find_symbol`, `code_graph`, `phrase_search`, `get_file_context`) with zero skill instructions (tests raw tool discoverability).
- **`arm4` (Preloaded TreeDB MCP + `treedb-repo-mcp-search` Skill):** Same tools + concise search playbook in system instructions.
- **`arm5_unscoped` (Cross-Incident Global Memory — Negative-Control Ablation):** Repo-wide persistent `memory_pack` + `memory_retain` across sequential incidents (tests whether naive un-scoped incident memory causes cross-incident confirmation bias).
- **`arm5_scoped` (Incident/Issue-Scoped 2-Phase Working Memory):** Strictly isolated per task via `namespace="incident:<id>"` / `branch="incident/<id>"` — Phase 1 Scout (`6` turns) persists verified anchors via `memory_handoff`, Phase 2 Fresh-Context Resolver (`6` turns, clean context window) recalls ONLY the compact `600`-token `memory_pack` and verifies exact files/symbols. Models real `/compact` and multi-subagent handoffs with zero cross-task leakage.

---

## 1. ORCA-Bench Active-Fault SRE RCA & Code-Localization Pilot (`N=23`, `115` Trials)

Stratified across `8 Easy / 7 Medium / 8 Hard` active-fault incidents from [`ORCA-bench/ORCA-bench`](https://github.com/ORCA-bench/ORCA-bench) (`arXiv:2607.28545`, excluding healthy `control` windows) on `open-telemetry/opentelemetry-demo@2.2.0` (`609` polyglot files across 15 microservices), with strictly sanitized zero-leakage telemetry tools (`feature_flag`, `description`, `cause`, `mechanism`, `signal_layer`, and `flagd` meta metrics stripped and verified by automated leakage assertion). Model: `gemini-3-flash-preview` (`temperature=0`, `max_turns=12`).

| Arm | RCA Exact Accuracy | File Localization | Path Hallucination | Mean Total Tokens | Easy / Medium / Hard RCA |
| --- | ---: | ---: | ---: | ---: | :---: |
| **`arm0` (Vanilla Grep/Read)** | `52.2%` (`12/23`) | `82.6%` | `17.4%` (`4/23`) | `36,294` | `62.5% / 42.9% / 50.0%` |
| **`arm2` (TreeDB MCP, No Skill)** | `65.2%` (`+13.0 pp`) | `78.3%` | `4.3%` (`1/23`) | `51,704` | `62.5% / 71.4% / 62.5%` |
| **`arm4` (TreeDB MCP + Search Skill)** | **`87.0%` (`+34.8 pp`)** | **`91.3%`** | **`0.0%` (`0/23`)** | `69,384` | **`75.0% / 85.7% / 100.0%`** |
| **`arm5_unscoped` (Cross-Incident Memory)** | `73.9%` (`+21.7 pp`) | `87.0%` | `13.0%` | `82,208` | `50.0% / 85.7% / 87.5%` |
| **`arm5_scoped` (Incident-Scoped 2-Phase Handoff)** | `73.9%` (`+21.7 pp`) | `87.0%` | `8.7%` | **`58,500`** | **`75.0%`** / `71.4%` / `75.0%` |

### Key Takeaways
1. **MCP + Skill compounds massively:** Adding TreeDB MCP alone (`arm2`) raises RCA accuracy by **`+13.0 pp`** and cuts path hallucinations `4×` (`17.4% → 4.3%`). Adding the concise `treedb-repo-mcp-search` skill (`arm4`) adds another **`+21.8 pp`**, reaching **`87.0%` overall (`+34.8 pp` vs. vanilla)**, **`100.0%` (`8/8`) on Hard incidents**, **`91.3%` file localization**, and **`0.0%` path hallucinations**.
2. **Scoping memory within an incident eliminates cross-incident confirmation bias and cuts tokens:** Naive cross-incident memory (`arm5_unscoped`) regressed Easy accuracy (`75.0% → 50.0%`) when distinct incidents hit the same service and cost `82.2k` tokens. Scoping memory to `namespace="incident:<id>"` (`arm5_scoped`) restored Easy accuracy to **`75.0%`**, cut hallucinations (`13.0% → 8.7%`), and reduced total tokens by **`-28.8%` vs. unscoped** (`82,208 → 58,500`) and **`-15.7%` vs. single-context `arm4`** (`69,384 → 58,500`).
3. **Methodology caveat:** This pilot uses sanitized observable telemetry extracted from ORCA-Bench's `share-2w/json` incident records + the real `opentelemetry-demo@2.2.0` codebase (not the `25.64 GB` DinD Prometheus/Jaeger/OpenSearch Harbor snapshot). Use [`harbor_adapter/treedb_harbor_agent.py`](harbor_adapter/treedb_harbor_agent.py) to run the exact same arms on the official Harbor DinD leaderboard.

---

## 2. SWE-bench Verified Multi-Repo Issue Localization Pilot (`N=20`, `80` Trials)

`20` real issues from `princeton-nlp/SWE-bench_Verified` across `5` Python repositories (`astropy/astropy`, `psf/requests`, `pydata/xarray`, `pylint-dev/pylint`, `pytest-dev/pytest`; `4` issues per repo), with every trial strictly pinned to each issue's exact historical `base_commit` (via `git show`/`git grep <sha>` for Arm 0 and TreeDB's commit-pinned `ref=<base_commit>` overlay for Arms 2/4/5). Model: `gemini-3-flash-preview` (`temperature=0`).

| Arm | Gold File Hit Rate | Mean Gold File Recall | Mean Hunk Symbol Recall | Mean Total Tokens | Mean Wall |
| --- | ---: | ---: | ---: | ---: | ---: |
| **`arm0` (Vanilla Grep/Read)** | `50.0%` (`10/20`) | `0.475` | `0.460` | `53,762` | `45.32 s` |
| **`arm2` (TreeDB MCP, No Skill)** | `50.0%` (`10/20`) | `0.425` | `0.460` | `59,892` | `48.71 s` |
| **`arm4` (TreeDB MCP + Search Skill)** | `60.0%` (`+10.0 pp`) | `0.512` | `0.460` | `85,653` | `50.71 s` |
| **`arm5_scoped` (Issue-Scoped 2-Phase Handoff)** | **`75.0%` (`+25.0 pp`)** | **`0.650` (`+36.8%`)** | **`0.535` (`+16.3%`)** | **`58,638` (`-31.5%` vs `arm4`)** | `47.92 s` |

### Key Takeaway
On multi-thousand-file real SWE-bench repositories, **issue-scoped 2-phase TreeDB working memory (`arm5_scoped`)** delivered the strongest jump of any arm: **`+25.0 pp` gold file hit (`50.0% → 75.0%`)**, **`+36.8%` higher gold file recall (`0.475 → 0.650`)**, and **`+16.3%` higher hunk symbol recall (`0.460 → 0.535`)**, while **cutting total tokens `-31.5%` below single-context `arm4`** (`85,653 → 58,638`) by compacting Phase 1 exploration into a `600`-token `memory_pack` before Phase 2 verification.

---

## 3. Multi-Framework Token-Diet v2 (`gomap` + `opentelemetry-demo`)

Nuanced multi-hop codebase tasks ([`tasks_multiframework.json`](tasks_multiframework.json)) across `snissn/gomap` (`~7.6k` files) and `opentelemetry-demo` (`609` files) with exact API token accounting:

| Framework & Slice | Arm 0 (Vanilla) | Arm 2 (TreeDB MCP, No Skill) | Arm 4 (TreeDB MCP + Skill) | Arm 5 Scoped (`memory_handoff` → `memory_pack`) |
| --- | --- | --- | --- | --- |
| **`gemini-3-flash-preview` (`N=8`)** | `75.0%` pass (`0.875` sym), `10.38` turns, `22.44 s`, `63,210` tok | `87.5%` pass (`1.000` sym), `10.88` turns, `23.43 s`, `66,569` tok | **`87.5%` pass (`1.000` sym), `9.00` turns (`-13.3%`), `18.70 s` (`-16.7%`), `62,582` tok** | **`87.5%` pass (`1.000` sym), `62,414` tok** |
| **Claude Code CLI (`claude -p`, `N=3` valid)** | `66.7%` pass (`1.000` sym), `7.33` turns, `217,569` tok\* | `66.7%` pass (`1.000` sym), `7.67` turns, `231,129` tok\* | `66.7%` pass (`1.000` sym), `7.67` turns, `233,951` tok\* | *(single-session CLI)* |

### Honest Caveats
- **\*Claude Code CLI schema overhead on short lookups:** Claude Code's built-in prompt-cache system context dominates total token counts (`~200k+` cached tokens across 7–8 turns), and exposing all 22 MCP tool schemas adds ~14k schema overhead on short single-repo lookups when Claude's built-in `Grep`/`Read` already finds the answer. TreeDB's biggest end-to-end agent gains appear on **hard multi-hop incidents (`ORCA-Bench +34.8 pp`, `0%` hallucination)**, **commit-pinned multi-repo issue localization (`SWE-bench +25.0 pp`)**, and **context-compacted 2-phase handoffs (`-31.5%` tokens vs. `arm4`)**.
- **Codex CLI (`codex exec`):** Headless non-interactive `codex exec` returned `0` tokens in this shell environment (recorded as `codex: {}` in `results.json`).

## Reproduction

```sh
export GEMINI_API_KEY=...
python3 benchmarks/agent-evals/run_agent_evals.py \
  --suites orca,swebench,token_diet_v2 \
  --arms arm0,arm2,arm4,arm5_scoped \
  --concurrency 4 \
  --resume \
  --out benchmarks/agent-evals/results.json
```
