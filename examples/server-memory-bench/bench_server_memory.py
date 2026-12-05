#!/usr/bin/env python3
"""Benchmark TreeDB `memory-serve --compat=server-memory` vs `@modelcontextprotocol/server-memory`.

Stdlib-only stdio JSON-RPC 2.0 benchmark driver measuring:
  - Bulk populate wall time (create_entities + create_relations in batches)
  - Incremental add_observations latency (p50 / p95)
  - search_nodes latency (p50 / p95) + 100% exact-hit verification
  - open_nodes latency (p50 / p95) + 100% exact-hit verification
  - Live process tree RSS (MiB) and on-disk storage size (MiB)
"""

from __future__ import annotations

import argparse
import json
import math
import os
import queue
import select
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
from typing import Any


ENTITY_TYPES = ("service", "database", "queue", "worker", "gateway")
RELATION_TYPES = ("calls", "reads_from", "publishes_to", "depends_on")


class ScaleTimeoutError(Exception):
    """Raised when a server exceeds the per-scale timeout budget."""


class StdioMCPClient:
    """Minimal newline-delimited JSON-RPC 2.0 client over stdio with deadline support."""

    def __init__(self, cmd: list[str], env: dict[str, str], log_path: str) -> None:
        self._log_file = open(log_path, "wb")
        self.proc = subprocess.Popen(
            cmd,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=self._log_file,
            env=env,
            bufsize=0,
            start_new_session=True,
        )
        assert self.proc.stdin is not None
        os.set_blocking(self.proc.stdin.fileno(), False)
        self._next_id = 1
        self._lines: queue.Queue[bytes | None] = queue.Queue()
        self._reader = threading.Thread(target=self._read_stdout, daemon=True)
        self._reader.start()

    def _read_stdout(self) -> None:
        assert self.proc.stdout is not None
        try:
            for raw in self.proc.stdout:
                self._lines.put(raw)
        finally:
            self._lines.put(None)

    def _send(self, payload: dict[str, Any], deadline: float | None = None) -> None:
        assert self.proc.stdin is not None
        data = (json.dumps(payload, separators=(",", ":")) + "\n").encode("utf-8")
        fd = self.proc.stdin.fileno()
        view = memoryview(data)
        sent = 0
        while sent < len(data):
            if deadline is not None:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise ScaleTimeoutError("timed out writing request to server stdin")
            else:
                remaining = None
            _, writable, _ = select.select([], [fd], [], remaining)
            if not writable:
                raise ScaleTimeoutError("timed out writing request to server stdin")
            try:
                n = os.write(fd, view[sent:])
            except BlockingIOError:
                continue
            if n <= 0:
                raise BrokenPipeError("server stdin closed during write")
            sent += n

    def notify(self, method: str, params: dict[str, Any] | None = None, deadline: float | None = None) -> None:
        msg: dict[str, Any] = {"jsonrpc": "2.0", "method": method}
        if params is not None:
            msg["params"] = params
        self._send(msg, deadline=deadline)

    def request(
        self,
        method: str,
        params: dict[str, Any],
        deadline: float,
    ) -> dict[str, Any]:
        req_id = self._next_id
        self._next_id += 1
        self._send(
            {
                "jsonrpc": "2.0",
                "id": req_id,
                "method": method,
                "params": params,
            },
            deadline=deadline,
        )
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise ScaleTimeoutError(f"timed out waiting for response to {method}")
            try:
                raw = self._lines.get(timeout=remaining)
            except queue.Empty as exc:
                raise ScaleTimeoutError(f"timed out waiting for response to {method}") from exc
            if raw is None:
                rc = self.proc.poll()
                raise RuntimeError(f"server closed stdout unexpectedly (exit={rc})")
            line = raw.strip()
            if not line:
                continue
            try:
                msg = json.loads(line.decode("utf-8"))
            except json.JSONDecodeError:
                # Ignore any stray non-JSON stdout banner lines.
                continue
            if not isinstance(msg, dict) or msg.get("id") != req_id:
                continue
            if "error" in msg and msg["error"] is not None:
                raise RuntimeError(f"JSON-RPC error on {method}: {msg['error']}")
            return msg.get("result", {})

    def call_tool(
        self,
        name: str,
        arguments: dict[str, Any],
        deadline: float,
    ) -> dict[str, Any]:
        res = self.request(
            "tools/call",
            {"name": name, "arguments": arguments},
            deadline=deadline,
        )
        if res.get("isError"):
            raise RuntimeError(f"tool {name} returned isError: {res}")
        return res

    def close(self) -> None:
        if self.proc.stdin is not None:
            try:
                self.proc.stdin.close()
            except OSError:
                pass
        try:
            os.killpg(self.proc.pid, signal.SIGTERM)
        except ProcessLookupError:
            pass
        except OSError:
            try:
                self.proc.terminate()
            except OSError:
                pass
        try:
            self.proc.wait(timeout=3.0)
        except subprocess.TimeoutExpired:
            try:
                os.killpg(self.proc.pid, signal.SIGKILL)
            except OSError:
                self.proc.kill()
            try:
                self.proc.wait(timeout=2.0)
            except subprocess.TimeoutExpired:
                pass
        try:
            self._log_file.close()
        except OSError:
            pass


def extract_graph_payload(tool_result: dict[str, Any]) -> dict[str, Any]:
    """Extract {entities, relations} from either structuredContent or content[0].text."""
    sc = tool_result.get("structuredContent")
    if isinstance(sc, dict) and "entities" in sc:
        return sc
    content = tool_result.get("content") or []
    for item in content:
        if isinstance(item, dict) and item.get("type") == "text":
            text = item.get("text", "")
            parsed = json.loads(text)
            if isinstance(parsed, dict):
                return parsed
    raise RuntimeError(f"unable to extract graph JSON from tool result: {tool_result!r}")


def process_tree_rss_mib(root_pid: int) -> float:
    """Return total RSS in MiB for root_pid and all its descendant processes."""
    try:
        out = subprocess.check_output(
            ["ps", "-eo", "pid=,ppid=,rss="],
            text=True,
            stderr=subprocess.DEVNULL,
        )
    except (OSError, subprocess.SubprocessError):
        return 0.0
    children: dict[int, list[int]] = {}
    rss_kb: dict[int, int] = {}
    for line in out.splitlines():
        parts = line.split()
        if len(parts) != 3:
            continue
        try:
            pid, ppid, rss = int(parts[0]), int(parts[1]), int(parts[2])
        except ValueError:
            continue
        children.setdefault(ppid, []).append(pid)
        rss_kb[pid] = rss

    total_kb = 0
    stack = [root_pid]
    seen: set[int] = set()
    while stack:
        cur = stack.pop()
        if cur in seen:
            continue
        seen.add(cur)
        total_kb += rss_kb.get(cur, 0)
        stack.extend(children.get(cur, ()))
    return total_kb / 1024.0


def dir_size_mib(path: str) -> float:
    """Return recursive on-disk size in MiB for a file or directory."""
    if not os.path.exists(path):
        return 0.0
    if os.path.isfile(path):
        return os.path.getsize(path) / (1024.0 * 1024.0)
    total = 0
    for root, _dirs, files in os.walk(path):
        for fname in files:
            fpath = os.path.join(root, fname)
            try:
                total += os.path.getsize(fpath)
            except OSError:
                pass
    return total / (1024.0 * 1024.0)


def wal_excl_size_mib(path: str) -> float:
    """Return recursive on-disk size in MiB excluding wal/ dirs and commitlog files."""
    if not os.path.exists(path):
        return 0.0
    if os.path.isfile(path):
        return os.path.getsize(path) / (1024.0 * 1024.0)
    total = 0
    for root, _dirs, files in os.walk(path):
        rel = os.path.relpath(root, path)
        dir_parts = [] if rel == "." else rel.replace("\\", "/").split("/")
        if any(part.lower() == "wal" for part in dir_parts):
            continue
        for fname in files:
            low = fname.lower()
            if "commitlog" in low or low.startswith("commit-"):
                continue
            fpath = os.path.join(root, fname)
            try:
                total += os.path.getsize(fpath)
            except OSError:
                pass
    return total / (1024.0 * 1024.0)


def resolve_compact_mode(flag_val: str, scale: int) -> str:
    if flag_val == "auto":
        return "maintain" if scale <= 250_000 else "storage"
    return flag_val


def run_treedb_compact(
    treedb_bin: str,
    storage_path: str,
    compact_mode: str,
    timeout_sec: float,
) -> dict[str, Any]:
    cmd = [treedb_bin, "db", "compact", "--db", storage_path, "--json"]
    if compact_mode == "maintain":
        cmd.append("--maintain")
    proc = subprocess.run(
        cmd,
        capture_output=True,
        text=True,
        timeout=max(300.0, timeout_sec * 2.0),
        check=True,
    )
    return json.loads(proc.stdout)


def percentile(samples: list[float], pct: float) -> float:
    if not samples:
        return 0.0
    ordered = sorted(samples)
    if len(ordered) == 1:
        return ordered[0]
    rank = (pct / 100.0) * (len(ordered) - 1)
    lo = int(math.floor(rank))
    hi = int(math.ceil(rank))
    if lo == hi:
        return ordered[lo]
    frac = rank - lo
    return ordered[lo] * (1.0 - frac) + ordered[hi] * frac


def build_dataset(scale: int) -> tuple[list[dict[str, Any]], list[dict[str, Any]]]:
    entities = [
        {
            "name": f"service-{i:06d}",
            "entityType": ENTITY_TYPES[i % len(ENTITY_TYPES)],
            "observations": [
                f"unique_ref token_{i:06d} for workload node {i}",
                f"owner=team-{i % 20:02d} region=us-east-{i % 4} tier={i % 3}",
                f"handles RPC workflow stage {i % 17} with target SLO 99.9%",
            ],
        }
        for i in range(scale)
    ]
    relations = [
        {
            "from": f"service-{i:06d}",
            "to": f"service-{(i + 1) % scale:06d}",
            "relationType": RELATION_TYPES[i % len(RELATION_TYPES)],
        }
        for i in range(scale)
    ]
    return entities, relations


def select_indices(scale: int, ops: int) -> list[int]:
    count = min(ops, scale)
    if count <= 1:
        return [0]
    step = (scale - 1) / float(count - 1)
    return [int(round(k * step)) for k in range(count)]


def run_single_server(
    label: str,
    cmd: list[str],
    extra_env: dict[str, str],
    storage_path: str,
    log_path: str,
    entities: list[dict[str, Any]],
    relations: list[dict[str, Any]],
    batch_size: int,
    ops: int,
    timeout_sec: float,
) -> dict[str, Any]:
    scale = len(entities)
    env = os.environ.copy()
    env.update(extra_env)

    client = StdioMCPClient(cmd=cmd, env=env, log_path=log_path)
    started = time.monotonic()
    deadline = started + timeout_sec

    try:
        # Handshake (do not count cold startup in bulk populate time).
        client.request(
            "initialize",
            {
                "protocolVersion": "2024-11-05",
                "capabilities": {},
                "clientInfo": {"name": "server-memory-bench", "version": "1.0.0"},
            },
            deadline=deadline,
        )
        client.notify("notifications/initialized", deadline=deadline)

        # Reset the per-scale benchmark budget after handshake so cold npx boot doesn't skew timeout.
        deadline = time.monotonic() + timeout_sec

        # 1. Bulk populate (create_entities + create_relations in batches).
        t0 = time.perf_counter()
        for start in range(0, scale, batch_size):
            batch = entities[start : start + batch_size]
            client.call_tool("create_entities", {"entities": batch}, deadline=deadline)
        for start in range(0, scale, batch_size):
            batch = relations[start : start + batch_size]
            client.call_tool("create_relations", {"relations": batch}, deadline=deadline)
        bulk_sec = time.perf_counter() - t0

        indices = select_indices(scale, ops)

        # 2. Incremental add_observations (single-entity mutations).
        add_obs_ms: list[float] = []
        for k, idx in enumerate(indices):
            ent_name = f"service-{idx:06d}"
            obs_text = f"bench_mutation_{k:03d} updated_node={idx:06d}"
            t1 = time.perf_counter()
            client.call_tool(
                "add_observations",
                {
                    "observations": [
                        {"entityName": ent_name, "contents": [obs_text]}
                    ]
                },
                deadline=deadline,
            )
            add_obs_ms.append((time.perf_counter() - t1) * 1000.0)

        # 3. search_nodes (targeted queries + exact-hit verification).
        search_ms: list[float] = []
        search_hits = 0
        for idx in indices:
            expected_name = f"service-{idx:06d}"
            query = f"token_{idx:06d}"
            t1 = time.perf_counter()
            res = client.call_tool("search_nodes", {"query": query}, deadline=deadline)
            search_ms.append((time.perf_counter() - t1) * 1000.0)
            graph = extract_graph_payload(res)
            ents = [e for e in graph.get("entities", []) if isinstance(e, dict)]
            rels = [r for r in graph.get("relations", []) if isinstance(r, dict)]
            if len(ents) == 1 and ents[0].get("name") == expected_name and len(rels) == 0:
                search_hits += 1

        # 4. open_nodes (point lookups + exact-hit & mutation verification).
        open_ms: list[float] = []
        open_hits = 0
        for k, idx in enumerate(indices):
            expected_name = f"service-{idx:06d}"
            expected_obs = f"bench_mutation_{k:03d} updated_node={idx:06d}"
            t1 = time.perf_counter()
            res = client.call_tool("open_nodes", {"names": [expected_name]}, deadline=deadline)
            open_ms.append((time.perf_counter() - t1) * 1000.0)
            graph = extract_graph_payload(res)
            ents = [e for e in graph.get("entities", []) if isinstance(e, dict)]
            rels = [r for r in graph.get("relations", []) if isinstance(r, dict)]
            if (
                len(ents) == 1
                and ents[0].get("name") == expected_name
                and expected_obs in (ents[0].get("observations") or [])
                and len(rels) == 0
            ):
                open_hits += 1

        rss_mib = process_tree_rss_mib(client.proc.pid)
        disk_mib = dir_size_mib(storage_path)
        disk_wal_excl_mib = wal_excl_size_mib(storage_path)

        correctness_ok = (search_hits == len(indices)) and (open_hits == len(indices))
        return {
            "server": label,
            "scale": scale,
            "status": "ok",
            "bulk_sec": round(bulk_sec, 4),
            "add_obs_p50_ms": round(percentile(add_obs_ms, 50), 3),
            "add_obs_p95_ms": round(percentile(add_obs_ms, 95), 3),
            "search_p50_ms": round(percentile(search_ms, 50), 3),
            "search_p95_ms": round(percentile(search_ms, 95), 3),
            "open_p50_ms": round(percentile(open_ms, 50), 3),
            "open_p95_ms": round(percentile(open_ms, 95), 3),
            "rss_mib": round(rss_mib, 2),
            "disk_mib": round(disk_mib, 2),
            "disk_wal_excl_mib": round(disk_wal_excl_mib, 2),
            "disk_compacted_mib": None,
            "compact_sec": None,
            "search_hits": f"{search_hits}/{len(indices)}",
            "open_hits": f"{open_hits}/{len(indices)}",
            "correctness_ok": correctness_ok,
        }
    except ScaleTimeoutError as exc:
        return {
            "server": label,
            "scale": scale,
            "status": "timeout",
            "error": str(exc),
            "timeout_sec": timeout_sec,
        }
    finally:
        client.close()


def format_markdown_table(results: list[dict[str, Any]]) -> str:
    headers = [
        "Scale (Entities / Rels)",
        "Server",
        "Bulk Populate",
        "add_observations p50 / p95",
        "search_nodes p50 / p95",
        "open_nodes p50 / p95",
        "RSS (MiB)",
        "Disk (Uncompacted)",
        "Disk (WAL-Excl)",
        "Disk (Compacted)",
        "Compact Time",
        "Correctness",
    ]
    lines = [
        "| " + " | ".join(headers) + " |",
        "|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---|",
    ]
    for r in results:
        scale_str = f"{r['scale']:,}"
        srv = r["server"]
        if r["status"] != "ok":
            status_cell = f"TIMEOUT (>{int(r.get('timeout_sec', 0))}s)" if r["status"] == "timeout" else f"ERROR ({r.get('error', 'failed')})"
            lines.append(
                f"| {scale_str} | {srv} | {status_cell} | — | — | — | — | — | — | — | — | — |"
            )
            continue
        bulk_s = f"{r['bulk_sec']:.2f} s"
        add_s = f"{r['add_obs_p50_ms']:.2f} / {r['add_obs_p95_ms']:.2f} ms"
        search_s = f"{r['search_p50_ms']:.2f} / {r['search_p95_ms']:.2f} ms"
        open_s = f"{r['open_p50_ms']:.2f} / {r['open_p95_ms']:.2f} ms"
        rss_s = f"{r['rss_mib']:.1f}"
        disk_s = f"{r['disk_mib']:.2f} MiB"
        wal_excl_s = f"{r.get('disk_wal_excl_mib', r['disk_mib']):.2f} MiB"
        comp_mib = r.get("disk_compacted_mib")
        comp_s = f"{comp_mib:.2f} MiB" if comp_mib is not None else "—"
        comp_sec = r.get("compact_sec")
        comp_time_s = f"{comp_sec:.2f} s" if comp_sec is not None else "—"
        corr_s = f"PASS ({r['search_hits']}, {r['open_hits']})" if r["correctness_ok"] else f"FAIL ({r['search_hits']}, {r['open_hits']})"
        lines.append(
            f"| {scale_str} | {srv} | {bulk_s} | {add_s} | {search_s} | {open_s} | {rss_s} | {disk_s} | {wal_excl_s} | {comp_s} | {comp_time_s} | {corr_s} |"
        )
    return "\n".join(lines)


def main() -> int:
    parser = argparse.ArgumentParser(description="Benchmark TreeDB server-memory compat vs @modelcontextprotocol/server-memory")
    parser.add_argument("--treedb-bin", required=True, help="Path to treedb-repo-mcp binary")
    parser.add_argument("--work-dir", required=True, help="Temporary workspace directory")
    parser.add_argument("--scales", default="1000,10000,25000", help="Comma-separated entity counts")
    parser.add_argument("--batch-size", type=int, default=250, help="Batch size for create_entities/create_relations")
    parser.add_argument("--ops", type=int, default=50, help="Number of ops for add_observations/search_nodes/open_nodes")
    parser.add_argument("--scale-timeout", type=float, default=90.0, help="Per-server per-scale timeout in seconds")
    parser.add_argument("--skip-official", action="store_true", help="Skip @modelcontextprotocol/server-memory")
    parser.add_argument(
        "--compact-mode",
        choices=("auto", "maintain", "storage", "off"),
        default="auto",
        help="TreeDB post-close compaction mode: auto (maintain <=250k, storage >250k), maintain, storage, or off",
    )
    parser.add_argument("--json-out", default="", help="Optional path to write raw JSON results")
    args = parser.parse_args()

    scales = [int(s.strip()) for s in args.scales.split(",") if s.strip()]
    if not scales:
        print("No valid scales provided.", file=sys.stderr)
        return 2

    npx_path = None if args.skip_official else shutil.which("npx")
    if not args.skip_official and npx_path is None:
        print("[warn] npx not found on PATH; running TreeDB-only benchmark.", file=sys.stderr)

    results: list[dict[str, Any]] = []
    any_correctness_failure = False

    for scale in scales:
        print(f"\n=== Scale: {scale:,} entities + {scale:,} relations (batch={args.batch_size}, ops={args.ops}) ===", flush=True)
        entities, relations = build_dataset(scale)

        # 1. TreeDB memory-serve --compat=server-memory
        tdb_dir = os.path.join(args.work_dir, f"treedb_{scale}")
        os.makedirs(tdb_dir, exist_ok=True)
        tdb_log = os.path.join(args.work_dir, f"treedb_{scale}.log")
        print(f"  -> Running TreeDB memory-serve --compat=server-memory ...", flush=True)
        tdb_res = run_single_server(
            label="TreeDB (`--compat=server-memory`)",
            cmd=[
                args.treedb_bin,
                "memory-serve",
                "--compat=server-memory",
                "--data-dir",
                tdb_dir,
            ],
            extra_env={},
            storage_path=tdb_dir,
            log_path=tdb_log,
            entities=entities,
            relations=relations,
            batch_size=args.batch_size,
            ops=args.ops,
            timeout_sec=args.scale_timeout,
        )
        results.append(tdb_res)
        if tdb_res["status"] == "ok":
            compact_mode = resolve_compact_mode(args.compact_mode, scale)
            if compact_mode != "off":
                try:
                    c_data = run_treedb_compact(args.treedb_bin, tdb_dir, compact_mode, args.scale_timeout)
                    after = c_data.get("after", {})
                    tdb_res["disk_compacted_mib"] = round(after.get("total_bytes", 0) / (1024.0 * 1024.0), 2)
                    tdb_res["disk_compacted_wal_excl_mib"] = round(after.get("wal_excluded_bytes", 0) / (1024.0 * 1024.0), 2)
                    tdb_res["compact_sec"] = round(c_data.get("elapsed_ms", 0.0) / 1000.0, 3)
                    tdb_res["compact_mode"] = c_data.get("mode", compact_mode)
                except Exception as exc:
                    print(f"     [warn] db compact ({compact_mode}) failed: {exc}", file=sys.stderr, flush=True)
            comp_str = ""
            if tdb_res.get("disk_compacted_mib") is not None:
                comp_str = f"  compacted={tdb_res['disk_compacted_mib']:.2f}MiB ({tdb_res['compact_sec']:.2f}s)"
            print(
                f"     bulk={tdb_res['bulk_sec']:.2f}s  "
                f"add_obs={tdb_res['add_obs_p50_ms']:.2f}/{tdb_res['add_obs_p95_ms']:.2f}ms  "
                f"search={tdb_res['search_p50_ms']:.2f}/{tdb_res['search_p95_ms']:.2f}ms  "
                f"open={tdb_res['open_p50_ms']:.2f}/{tdb_res['open_p95_ms']:.2f}ms  "
                f"rss={tdb_res['rss_mib']:.1f}MiB  disk={tdb_res['disk_mib']:.2f}MiB  "
                f"wal_excl={tdb_res['disk_wal_excl_mib']:.2f}MiB{comp_str}  "
                f"ok={tdb_res['correctness_ok']}",
                flush=True,
            )
            if not tdb_res["correctness_ok"]:
                any_correctness_failure = True
        else:
            print(f"     {tdb_res['status'].upper()}: {tdb_res.get('error')}", flush=True)

        # 2. Official @modelcontextprotocol/server-memory
        if npx_path is not None:
            off_dir = os.path.join(args.work_dir, f"official_{scale}")
            os.makedirs(off_dir, exist_ok=True)
            off_file = os.path.join(off_dir, "memory.json")
            off_log = os.path.join(args.work_dir, f"official_{scale}.log")
            print(f"  -> Running @modelcontextprotocol/server-memory (JSON file) ...", flush=True)
            off_res = run_single_server(
                label="`@modelcontextprotocol/server-memory`",
                cmd=[npx_path, "-y", "@modelcontextprotocol/server-memory"],
                extra_env={"MEMORY_FILE_PATH": off_file},
                storage_path=off_dir,
                log_path=off_log,
                entities=entities,
                relations=relations,
                batch_size=args.batch_size,
                ops=args.ops,
                timeout_sec=args.scale_timeout,
            )
            results.append(off_res)
            if off_res["status"] == "ok":
                print(
                    f"     bulk={off_res['bulk_sec']:.2f}s  "
                    f"add_obs={off_res['add_obs_p50_ms']:.2f}/{off_res['add_obs_p95_ms']:.2f}ms  "
                    f"search={off_res['search_p50_ms']:.2f}/{off_res['search_p95_ms']:.2f}ms  "
                    f"open={off_res['open_p50_ms']:.2f}/{off_res['open_p95_ms']:.2f}ms  "
                    f"rss={off_res['rss_mib']:.1f}MiB  disk={off_res['disk_mib']:.2f}MiB  "
                    f"ok={off_res['correctness_ok']}",
                    flush=True,
                )
                if not off_res["correctness_ok"]:
                    any_correctness_failure = True
            else:
                print(f"     {off_res['status'].upper()}: {off_res.get('error')}", flush=True)

    print("\n### Benchmark Summary\n")
    print(format_markdown_table(results))

    if args.json_out:
        with open(args.json_out, "w", encoding="utf-8") as fh:
            json.dump({"results": results}, fh, indent=2)
        print(f"\nWrote JSON results to {args.json_out}")

    return 1 if any_correctness_failure else 0


if __name__ == "__main__":
    raise SystemExit(main())
