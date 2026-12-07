#!/usr/bin/env bash
# Reproducible benchmark harness comparing treedb-repo-mcp vs zzet/gortex
# on cold index time, incremental 1-file re-index time, and on-disk footprint.
#
# Usage:
#   ./benchmarks/vs-gortex/run.sh
#   TREEDB_BIN=./bin/treedb-repo-mcp GORTEX_BIN=$(which gortex) REPOS="gin nest" ./benchmarks/vs-gortex/run.sh

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"

TREEDB_BIN="${TREEDB_BIN:-}"
GORTEX_BIN="${GORTEX_BIN:-$(command -v gortex 2>/dev/null || true)}"
REPOS="${REPOS:-gin nest}"
WORKDIR_BASE="${WORKDIR:-}"
if [[ -n "${WORKDIR_BASE}" ]]; then
  mkdir -p "${WORKDIR_BASE}"
  OWNED_WORKDIR="$(mktemp -d "${WORKDIR_BASE}/bench_vs_gortex_XXXXXX")"
else
  OWNED_WORKDIR="$(mktemp -d /tmp/bench_vs_gortex_XXXXXX)"
fi
WORKDIR="${OWNED_WORKDIR}"
KEEP_WORKDIR="${KEEP_WORKDIR:-0}"

cleanup() {
  if [[ "${KEEP_WORKDIR}" != "1" ]]; then
    rm -rf "${OWNED_WORKDIR}"
  else
    echo "Keeping workdir: ${OWNED_WORKDIR}" >&2
  fi
}
trap cleanup EXIT

if [[ -z "${TREEDB_BIN}" ]]; then
  if command -v treedb-repo-mcp >/dev/null 2>&1; then
    TREEDB_BIN="$(command -v treedb-repo-mcp)"
  else
    TREEDB_BIN="${WORKDIR}/treedb-repo-mcp"
    echo "[build] Building treedb-repo-mcp (CGO_ENABLED=0) -> ${TREEDB_BIN}" >&2
    (cd "${REPO_ROOT}" && CGO_ENABLED=0 go build -o "${TREEDB_BIN}" ./cmd/treedb-repo-mcp)
  fi
fi

now_ms() {
  python3 -c 'import time; print(int(time.perf_counter() * 1000))'
}

run_quiet() {
  local log_file="${WORKDIR}/cmd.log"
  if ! "$@" >"${log_file}" 2>&1; then
    echo "[error] command failed: $*" >&2
    cat "${log_file}" >&2
    return 1
  fi
}

run_gortex_index() {
  local clone_dir="$1"
  local gx_db="$2"
  local primary_log="${WORKDIR}/gortex_primary.log"
  local fallback_log="${WORKDIR}/gortex_fallback.log"
  if "${GORTEX_BIN}" index --repo "${clone_dir}" --db "${gx_db}" >"${primary_log}" 2>&1; then
    return 0
  fi
  if (cd "${clone_dir}" && "${GORTEX_BIN}" index >"${fallback_log}" 2>&1); then
    return 0
  fi
  echo "[error] gortex index failed for ${clone_dir}" >&2
  echo "--- primary attempt: ${GORTEX_BIN} index --repo ${clone_dir} --db ${gx_db} ---" >&2
  cat "${primary_log}" >&2
  echo "--- fallback attempt: (cd ${clone_dir} && ${GORTEX_BIN} index) ---" >&2
  cat "${fallback_log}" >&2
  return 1
}

dir_bytes() {
  local target="$1"
  if [[ ! -e "${target}" ]]; then
    echo 0
    return
  fi
  if du -sb "${target}" >/dev/null 2>&1; then
    du -sb "${target}" | awk '{print $1}'
  else
    # macOS BSD du fallback (512-byte blocks)
    python3 - "$target" <<'PY'
import os, sys
total = 0
for root, _, files in os.walk(sys.argv[1]):
    for f in files:
        p = os.path.join(root, f)
        try:
            total += os.path.getsize(p)
        except OSError:
            pass
print(total)
PY
  fi
}

human_mib() {
  python3 - "$1" <<'PY'
import sys
b = int(sys.argv[1])
print(f"{b / (1024*1024):.2f} MiB")
PY
}

repo_url() {
  case "$1" in
    gin)  echo "https://github.com/gin-gonic/gin.git" ;;
    nest) echo "https://github.com/nestjs/nest.git" ;;
    *)    echo "Unknown repo key: $1 (expected gin or nest)" >&2; exit 1 ;;
  esac
}

touch_target_file() {
  case "$1" in
    gin)  echo "gin.go" ;;
    nest) echo "packages/core/nest-application.ts" ;;
  esac
}

echo "# treedb-repo-mcp vs gortex Benchmark Run"
echo ""
echo "- Host: \`$(hostname)\`"
echo "- Workdir: \`${WORKDIR}\`"
echo "- treedb-repo-mcp: \`${TREEDB_BIN}\`"
if [[ -n "${GORTEX_BIN}" ]]; then
  echo "- gortex: \`${GORTEX_BIN}\`"
else
  echo "- gortex: _(not found on PATH; set \`GORTEX_BIN=/path/to/gortex\` for side-by-side comparison)_"
fi
echo ""
echo "| Corpus | Files | Engine | Cold Index (ms) | Incremental 1-File (ms) | Disk Footprint |"
echo "| --- | ---: | --- | ---: | ---: | ---: |"

for key in ${REPOS}; do
  url="$(repo_url "${key}")"
  clone_dir="${WORKDIR}/src_${key}"
  echo "[clone] ${key} (${url}) -> ${clone_dir}" >&2
  git clone --depth=1 --quiet "${url}" "${clone_dir}"
  file_count="$(git -C "${clone_dir}" ls-files | wc -l | tr -d ' ')"
  edit_rel="$(touch_target_file "${key}")"
  edit_abs="${clone_dir}/${edit_rel}"

  # --- treedb-repo-mcp arm ---
  tdb_data="${WORKDIR}/treedb_${key}"
  mkdir -p "${tdb_data}"
  t0="$(now_ms)"
  run_quiet "${TREEDB_BIN}" sync --repo "${clone_dir}" --data-dir "${tdb_data}" --no-github --embed-preset lexical
  t1="$(now_ms)"
  tdb_cold_ms=$((t1 - t0))
  tdb_bytes="$(dir_bytes "${tdb_data}")"

  printf '\n// bench incremental touch treedb\n' >> "${edit_abs}"
  t2="$(now_ms)"
  run_quiet "${TREEDB_BIN}" sync --repo "${clone_dir}" --data-dir "${tdb_data}" --no-github --embed-preset lexical
  t3="$(now_ms)"
  tdb_inc_ms=$((t3 - t2))
  git -C "${clone_dir}" checkout -- "${edit_rel}"

  echo "| \`${key}\` | ${file_count} | \`treedb-repo-mcp\` | ${tdb_cold_ms} | ${tdb_inc_ms} | $(human_mib "${tdb_bytes}") |"

  # --- gortex arm (optional) ---
  if [[ -n "${GORTEX_BIN}" ]]; then
    gx_data="${WORKDIR}/gortex_${key}"
    mkdir -p "${gx_data}"
    g0="$(now_ms)"
    run_gortex_index "${clone_dir}" "${gx_data}/gortex.db"
    g1="$(now_ms)"
    gx_cold_ms=$((g1 - g0))
    if [[ -d "${clone_dir}/.gortex" ]]; then
      gx_bytes="$(dir_bytes "${clone_dir}/.gortex")"
    else
      gx_bytes="$(dir_bytes "${gx_data}")"
    fi

    printf '\n// bench incremental touch gortex\n' >> "${edit_abs}"
    g2="$(now_ms)"
    run_gortex_index "${clone_dir}" "${gx_data}/gortex.db"
    g3="$(now_ms)"
    gx_inc_ms=$((g3 - g2))
    git -C "${clone_dir}" checkout -- "${edit_rel}"
    rm -rf "${clone_dir}/.gortex"

    echo "| \`${key}\` | ${file_count} | \`gortex\` | ${gx_cold_ms} | ${gx_inc_ms} | $(human_mib "${gx_bytes}") |"
  fi
done
