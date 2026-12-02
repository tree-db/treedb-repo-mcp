# 3-Model × 4-Suite (`N=20`) `--code-only` Agent Benchmarks

Paired head-to-head agent evaluations comparing **Vanilla** (standard shell/grep/read) against **`treedb-repo-mcp --code-only`** (6-tool compact code-navigation surface: `search_code`, `phrase_search`, `find_symbol`, `code_graph`, `get_file_context`, `list_repos`; `5,974 B` `tools/list` vs `20,234 B` full 25-tool mode) across **4 real-world multi-file coding benchmarks (`N=20` tasks, `5` per suite)**:

1. **`CodeScaleBench` (`N=5`):** Large-repo closed-world architectural & call-chain analysis (e.g., Bazel 8.0, Apache Beam).
2. **`SWE-bench Pro (Hard)` (`N=5`):** Hard multi-file production bug localization.
3. **`SWE-PolyBench` (`N=5`):** Polyglot TypeScript/Java/Go/Rust/Python multi-file localization.
4. **`LocBench v1` (`N=5`):** Real-world multi-file issue localization (`fapolicy-analyzer`, `scipy`, `sancus-compiler`, `scikit-learn`, `webcompat.com`).

## Scoring Definition (`Mean Score` & `Pass`)

- On **`SWE-bench Pro (Hard)`**, **`SWE-PolyBench`**, and **`LocBench v1`** (`15/20` tasks): `score` is **`file_f1`** (`2 * precision * recall / (precision + recall)` against the PR's ground-truth modified files), with `pass = (score >= 0.50)`.
- On **`CodeScaleBench`** (`5/20` tasks): `score` is the official `CodeScaleBench` `composite_score` (combining weighted `file_set_match` F1, `symbol_resolution` recall, and `dependency_chain` recall), with `pass = (score >= 0.50)`.
- **`Mean Score`** is the unweighted 20-task mean of `score`.

## Aggregate Results (`N=20` Tasks per Model)

| Model (`Harness`) | Arm | Pass (`N=20`) | Mean Score | File Recall | `CodeScale` Chain Recall | Raw Tokens / Task | Tokens / Passed Task | Mean Turns | Mean Wall | Raw JSON |
| --- | --- | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | --- |
| **`gemini-4-hydrogen` (`MEDIUM`)** | Vanilla | `15/20` (`75%`) | `0.620` | `0.599` | `0.260` | `207.1k` | `276.1k` | `13.4` | `81.2s` | [`results_gemini_4_hydrogen_medium.json`](results_gemini_4_hydrogen_medium.json) |
| **`gemini-4-hydrogen` (`MEDIUM`)** | **TreeDB** | **`16/20` (`80%`)** | **`0.647`** | **`0.638`** | **`0.303`** | **`163.7k` (`-20.9%`)** | **`204.7k` (`-25.9%`)** | **`9.4` (`-29.9%`)** | **`64.4s` (`-20.7%`)** | [`results_gemini_4_hydrogen_medium.json`](results_gemini_4_hydrogen_medium.json) |
| **`gemini-4-neon` (`LOW`)**\* | Vanilla | `15/20` (`75%`) | `0.580` | `0.531` | `0.319` | `105.5k` | `140.7k` | `10.0` | `89.7s` | [`results_gemini_4_neon_low.json`](results_gemini_4_neon_low.json) |
| **`gemini-4-neon` (`LOW`)**\* | **TreeDB** | **`15/20` (`75%`)** | **`0.600`** | **`0.568`** | `0.303` | **`73.7k` (`-30.2%`)** | **`98.3k` (`-30.2%`)** | **`6.3` (`-37.0%`)** | **`78.8s` (`-12.2%`)** | [`results_gemini_4_neon_low.json`](results_gemini_4_neon_low.json) |
| **`gpt-6.2-sol` (`low`, Codex CLI)**† | Vanilla | `14/20` (`70%`) | `0.624` | `0.636` | `0.225` | `174.7k` | `249.5k` | — | `57.6s` | [`results_gpt_6_2_sol_low.json`](results_gpt_6_2_sol_low.json) |
| **`gpt-6.2-sol` (`low`, Codex CLI)**† | **TreeDB (`811876e`)** | **`16/20` (`80%`)** | **`0.635`** | `0.633` | **`0.299`** | **`133.9k` (`-23.4%`)** | **`167.4k` (`-32.9%`)** | — | **`51.6s` (`-10.4%`)** | [`results_gpt_6_2_sol_low.json`](results_gpt_6_2_sol_low.json) |

### Honest Caveats & Verification Artifacts
- **\*`gemini-4-neon (LOW)`:** `18/20` tasks ran on the v11 build; `2/20` (`scipy__scipy-5647` and `scikit-learn__scikit-learn-24076`) were carried over from v9 after AI Studio hit the monthly spend limit. An independent Antigravity-harness subagent verification on those 2 tasks against merged `811876e` is recorded separately in [`results_agy_subagent_locbench_2tasks.json`](results_agy_subagent_locbench_2tasks.json).
- **†`gpt-6.2-sol (low)`:** Suites `CodeScaleBench`, `SWE-bench Pro (Hard)`, and `SWE-PolyBench` ran on the pre-merge v12 build; `LocBench v1` (`N=5`) was re-run against merged `main` (`811876e`, standalone artifact [`results_gpt_6_2_sol_low_locbench_811876e.json`](results_gpt_6_2_sol_low_locbench_811876e.json)), flipping `scikit-learn__scikit-learn-24076` from `0.182` (FAIL) to `0.667` (PASS) and `webcompat__webcompat.com-2731` to `0.947` (PASS), lifting overall pass rate to `16/20` (`80%`) and `Mean Score` to `0.635` (above Vanilla's `0.624`).

## Files
- Manifest & prep: [`fast5_manifest.json`](fast5_manifest.json), [`prepare_fast5_benches.py`](prepare_fast5_benches.py) (clones pinned base commits into `/tmp/fast5_bench_repos` and fetches CodeScaleBench `oracle_checks.py` + `task_spec.json` into `/tmp/fast5_bench_meta/csb`)
- Runners: [`run_fast5_benches.py`](run_fast5_benches.py) (Gemini API), [`run_codex_benches.py`](run_codex_benches.py) (Codex CLI; auto-syncs missing TreeDB indexes before `--readonly` trials and runs preflight checks before spending tokens)
- Scorecards: [`results_gemini_4_hydrogen_medium.json`](results_gemini_4_hydrogen_medium.json), [`results_gemini_4_neon_low.json`](results_gemini_4_neon_low.json), [`results_gpt_6_2_sol_low.json`](results_gpt_6_2_sol_low.json), [`results_gpt_6_2_sol_low_locbench_811876e.json`](results_gpt_6_2_sol_low_locbench_811876e.json), [`results_agy_subagent_locbench_2tasks.json`](results_agy_subagent_locbench_2tasks.json)

## Reproduction

```sh
# 1. Provision pinned repo checkouts and CodeScaleBench oracle metadata
python3 benchmarks/agent-evals/fast5/prepare_fast5_benches.py

# 2. Build treedb-repo-mcp
go build -o /tmp/treedb-repo-mcp ./cmd/treedb-repo-mcp

# 3. Run Codex CLI evaluation (auto-syncs TreeDB indexes before trials)
python3 benchmarks/agent-evals/fast5/run_codex_benches.py \
  --treedb-bin /tmp/treedb-repo-mcp \
  --shared-idx-dir /tmp/fast5_idx \
  --model gpt-6.2-sol --effort low --resume \
  --out /tmp/fast5_codex_results.json

# 4. Run Gemini API evaluation
export GEMINI_API_KEY=...
python3 benchmarks/agent-evals/fast5/run_fast5_benches.py \
  --treedb-bin /tmp/treedb-repo-mcp \
  --shared-idx-dir /tmp/fast5_idx \
  --model gemini-4-hydrogen --thinking-level MEDIUM --resume \
  --out /tmp/fast5_gemini_results.json
```
