#!/usr/bin/env python3
"""1-command stdlib-only benchmark: TreeDB Unified (1 binary) vs 2-Store Python Baseline (SQLite + JSON).

Measures:
  - Bulk vector + graph ingest time (s)
  - Filtered top-k vector search p50 / p95 (ms) + recall/hit verification
  - Scoped graph 1-hop traversal p50 / p95 (ms) + exact hit verification
  - Peak RSS (MiB)
  - Disk Uncompacted / WAL-Excl / Compacted (`treedb-repo-mcp db compact --json`) + Compact Time
"""

from __future__ import annotations

import argparse
import heapq
import http.client
import json
import math
import os
import random
import re
import resource
import shutil
import socket
import sqlite3
import struct
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from typing import Any, Dict, List, Optional, Sequence, Tuple

ADAPTER_ROOT = Path(__file__).resolve().parent
REPO_ROOT = ADAPTER_ROOT.parents[1]
if str(ADAPTER_ROOT) not in sys.path:
    sys.path.insert(0, str(ADAPTER_ROOT))

from treedb_mem0 import TreeDBGraphStore, TreeDBMem0Client, TreeDBVectorStore  # noqa: E402


def _find_free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


def _resolve_binary(cli_bin: str) -> str:
    if cli_bin:
        return cli_bin
    env_bin = os.environ.get("TREEDB_MCP_BIN")
    if env_bin and os.path.isfile(env_bin) and os.access(env_bin, os.X_OK):
        return env_bin
    for cand in (
        REPO_ROOT / "bin" / "treedb-repo-mcp",
        REPO_ROOT / "treedb-repo-mcp",
    ):
        if cand.is_file() and os.access(cand, os.X_OK):
            return str(cand)
    which = shutil.which("treedb-repo-mcp")
    if which:
        return which
    raise RuntimeError(
        "treedb-repo-mcp binary not found; pass --binary or set TREEDB_MCP_BIN"
    )


def _dir_size_bytes(path: str) -> int:
    total = 0
    for root, _, files in os.walk(path):
        for f in files:
            fp = os.path.join(root, f)
            try:
                total += os.path.getsize(fp)
            except OSError:
                pass
    return total


def _proc_peak_rss_mib(pid: int) -> float:
    status_path = f"/proc/{pid}/status"
    if os.path.isfile(status_path):
        try:
            with open(status_path, "r", encoding="utf-8") as fh:
                for line in fh:
                    if line.startswith("VmHWM:"):
                        kb = int(line.split()[1])
                        return kb / 1024.0
        except Exception:
            pass
    try:
        out = subprocess.check_output(["ps", "-o", "rss=", "-p", str(pid)], text=True).strip()
        return int(out) / 1024.0
    except Exception:
        return 0.0


def _self_peak_rss_mib() -> float:
    ru = resource.getrusage(resource.RUSAGE_SELF).ru_maxrss
    if sys.platform == "darwin":
        return ru / (1024.0 * 1024.0)
    return ru / 1024.0


def _parse_docker_mem_mib(raw: str) -> float:
    """Parse the usage side of `docker stats --format '{{.MemUsage}}'` (e.g. '142.3MiB / 31.2GiB')."""
    head = raw.strip().split("/")[0].strip()
    m = re.match(r"^([0-9]+(?:\.[0-9]+)?)\s*([A-Za-z]+)$", head)
    if not m:
        return 0.0
    val = float(m.group(1))
    unit = m.group(2).lower()
    if unit in ("b", "bytes"):
        return val / (1024.0 * 1024.0)
    if unit in ("kib", "kb", "k"):
        return val / 1024.0
    if unit in ("mib", "mb", "m"):
        return val
    if unit in ("gib", "gb", "g"):
        return val * 1024.0
    if unit in ("tib", "tb", "t"):
        return val * 1024.0 * 1024.0
    return val


def _docker_container_mem_mib(container_name: str) -> float:
    try:
        out = subprocess.check_output(
            ["docker", "stats", "--no-stream", "--format", "{{.MemUsage}}", container_name],
            text=True,
            stderr=subprocess.DEVNULL,
        )
        return _parse_docker_mem_mib(out)
    except Exception:
        return 0.0


def _percentile_ms(samples: Sequence[float], pct: float) -> float:
    if not samples:
        return 0.0
    s = sorted(samples)
    idx = min(len(s) - 1, max(0, int(math.ceil((pct / 100.0) * len(s))) - 1))
    return s[idx] * 1000.0


def _make_dataset(
    scale: int, dims: int, seed: int = 42
) -> Tuple[
    List[str],
    List[List[float]],
    List[Dict[str, Any]],
    List[Tuple[str, Dict[str, Any]]],
    int,
]:
    rng = random.Random(seed + scale)
    num_users = max(10, min(100, scale // 20))
    ids: List[str] = []
    vectors: List[List[float]] = []
    payloads: List[Dict[str, Any]] = []
    edges: List[Tuple[str, Dict[str, Any]]] = []

    # Generate clustered unit-normalized vectors so cosine NN is realistic and verifiable
    for i in range(scale):
        uid = f"user_{i % num_users}"
        pid = f"mem_{i}"
        vec = [rng.gauss(0.0, 1.0) for _ in range(dims)]
        # Give each item a subtle deterministic topic bias
        vec[i % dims] += 2.5
        norm = math.sqrt(sum(x * x for x in vec)) or 1.0
        vec = [round(x / norm, 5) for x in vec]
        ids.append(pid)
        vectors.append(vec)
        payloads.append(
            {
                "user_id": uid,
                "category": f"cat_{i % 5}",
                "idx": i,
                "data": f"memory fact {i} for {uid}",
            }
        )
        edges.append(
            (
                uid,
                {
                    "source": f"entity_{i % max(5, num_users)}",
                    "relationship": f"rel_{i % 7}",
                    "destination": f"target_{i}",
                    "source_type": "entity",
                    "destination_type": "concept",
                },
            )
        )
    return ids, vectors, payloads, edges, num_users


def _run_treedb_benchmark(
    binary: str,
    scale: int,
    dims: int,
    ops: int,
    top_k: int,
    ids: List[str],
    vectors: List[List[float]],
    payloads: List[Dict[str, Any]],
    edges: List[Tuple[str, Dict[str, Any]]],
    num_users: int,
) -> Dict[str, Any]:
    tmpdir = tempfile.mkdtemp(prefix=f"bench_mem0_treedb_{scale}_")
    port = _find_free_port()
    url = f"http://127.0.0.1:{port}"
    proc = subprocess.Popen(
        [
            binary,
            "memory-serve",
            "--data-dir",
            tmpdir,
            "--http",
            f"127.0.0.1:{port}",
            "--enable-mem0-api",
        ],
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
    )
    client = TreeDBMem0Client(url, timeout=60.0)
    try:
        deadline = time.monotonic() + 20.0
        while time.monotonic() < deadline:
            if proc.poll() is not None:
                err = proc.stderr.read().decode("utf-8", errors="replace") if proc.stderr else ""
                raise RuntimeError(f"treedb-repo-mcp failed to start: {err}")
            try:
                if client.health().get("ok"):
                    break
            except Exception:
                time.sleep(0.05)

        vec = TreeDBVectorStore(
            collection_name="bench_mem0",
            embedding_model_dims=dims,
            metric="cosine",
            client=client,
        )
        graph = TreeDBGraphStore(client=client)

        # Group edges by user_id for realistic scoped bulk ingest
        by_user: Dict[str, List[Dict[str, Any]]] = {}
        for uid, rel in edges:
            by_user.setdefault(uid, []).append(rel)

        t0 = time.perf_counter()
        batch_size = 500
        for start in range(0, scale, batch_size):
            end = min(start + batch_size, scale)
            vec.insert(
                vectors=vectors[start:end],
                payloads=payloads[start:end],
                ids=ids[start:end],
            )
        for uid, rels in by_user.items():
            for start in range(0, len(rels), batch_size):
                graph.add(rels[start : start + batch_size], filters={"user_id": uid})
        ingest_s = time.perf_counter() - t0

        # Filtered vector search latency + exact self-hit verification
        vec_latencies: List[float] = []
        vec_hits_ok = 0
        rng = random.Random(100 + scale)
        query_indices = [rng.randrange(scale) for _ in range(ops)]
        for qi in query_indices:
            uid = payloads[qi]["user_id"]
            ts = time.perf_counter()
            res = vec.search("", vectors=vectors[qi], limit=top_k, filters={"user_id": uid})
            vec_latencies.append(time.perf_counter() - ts)
            if any(item.id == ids[qi] for item in res) and all(
                item.payload.get("user_id") == uid for item in res
            ):
                vec_hits_ok += 1

        # Scoped graph 1-hop traversal latency + exact hit verification
        graph_limit = max(100, (scale // max(1, num_users)) + 16)
        graph_latencies: List[float] = []
        graph_hits_ok = 0
        for qi in query_indices:
            uid = payloads[qi]["user_id"]
            ent = f"entity_{qi % max(5, num_users)}"
            ts = time.perf_counter()
            rels = graph.search(filters={"user_id": uid}, entities=[ent], limit=graph_limit)
            graph_latencies.append(time.perf_counter() - ts)
            if any(r["destination"] == f"target_{qi}" for r in rels):
                graph_hits_ok += 1

        peak_rss_mib = _proc_peak_rss_mib(proc.pid)
        client.close()

        # Stop server cleanly before running `db compact --json`
        proc.terminate()
        proc.wait(timeout=15)

        uncompacted_bytes = _dir_size_bytes(tmpdir)
        compact_out = subprocess.check_output(
            [binary, "db", "compact", "--db", tmpdir, "--json"],
            text=True,
        )
        compact_json = json.loads(compact_out)
        wal_excl_before = compact_json.get("before", {}).get("wal_excluded_bytes", uncompacted_bytes)
        compacted_bytes = compact_json.get("after", {}).get("wal_excluded_bytes", _dir_size_bytes(tmpdir))
        compact_ms = float(compact_json.get("elapsed_ms", 0.0))

        return {
            "engine": "TreeDB Unified (1 binary)",
            "scale": scale,
            "ingest_s": round(ingest_s, 3),
            "vec_p50_ms": round(_percentile_ms(vec_latencies, 50), 3),
            "vec_p95_ms": round(_percentile_ms(vec_latencies, 95), 3),
            "vec_recall_pct": round(100.0 * vec_hits_ok / max(1, ops), 1),
            "graph_p50_ms": round(_percentile_ms(graph_latencies, 50), 3),
            "graph_p95_ms": round(_percentile_ms(graph_latencies, 95), 3),
            "graph_hit_pct": round(100.0 * graph_hits_ok / max(1, ops), 1),
            "peak_rss_mib": round(peak_rss_mib, 2),
            "disk_uncompacted_mib": round(uncompacted_bytes / (1024 * 1024), 2),
            "disk_wal_excl_mib": round(wal_excl_before / (1024 * 1024), 2),
            "disk_compacted_mib": round(compacted_bytes / (1024 * 1024), 2),
            "compact_ms": round(compact_ms, 1),
        }
    finally:
        client.close()
        if proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                proc.kill()
        if proc.stdout:
            proc.stdout.close()
        if proc.stderr:
            proc.stderr.close()
        shutil.rmtree(tmpdir, ignore_errors=True)


def _run_sqlite_json_baseline(
    scale: int,
    dims: int,
    ops: int,
    top_k: int,
    ids: List[str],
    vectors: List[List[float]],
    payloads: List[Dict[str, Any]],
    edges: List[Tuple[str, Dict[str, Any]]],
    num_users: int,
) -> Dict[str, Any]:
    """2-Store Python baseline: SQLite vector table + persisted JSON adjacency graph."""
    tmpdir = tempfile.mkdtemp(prefix=f"bench_mem0_baseline_{scale}_")
    db_path = os.path.join(tmpdir, "vectors.sqlite")
    graph_path = os.path.join(tmpdir, "graph.json")
    try:
        conn = sqlite3.connect(db_path)
        conn.execute("PRAGMA journal_mode=WAL")
        conn.execute(
            "CREATE TABLE points (id TEXT PRIMARY KEY, user_id TEXT, vec BLOB, payload TEXT)"
        )
        conn.execute("CREATE INDEX idx_points_user ON points(user_id)")

        pack_fmt = f"<{dims}f"
        t0 = time.perf_counter()
        rows = [
            (
                ids[i],
                payloads[i]["user_id"],
                struct.pack(pack_fmt, *vectors[i]),
                json.dumps(payloads[i], separators=(",", ":")),
            )
            for i in range(scale)
        ]
        conn.executemany("INSERT OR REPLACE INTO points VALUES (?, ?, ?, ?)", rows)
        conn.commit()

        # Store 2: JSON adjacency graph persisted to disk
        adj: Dict[str, List[Dict[str, Any]]] = {}
        for uid, rel in edges:
            adj.setdefault(uid, []).append(rel)
        with open(graph_path, "w", encoding="utf-8") as fh:
            json.dump(adj, fh, separators=(",", ":"))
        ingest_s = time.perf_counter() - t0

        rng = random.Random(100 + scale)
        query_indices = [rng.randrange(scale) for _ in range(ops)]

        # Filtered vector search: SQLite index scan + exact cosine in Python
        vec_latencies: List[float] = []
        vec_hits_ok = 0
        for qi in query_indices:
            uid = payloads[qi]["user_id"]
            qvec = vectors[qi]
            ts = time.perf_counter()
            cur = conn.execute("SELECT id, vec, payload FROM points WHERE user_id = ?", (uid,))
            scored: List[Tuple[float, str, str]] = []
            for pid, vblob, pl_str in cur:
                v = struct.unpack(pack_fmt, vblob)
                dot = sum(a * b for a, b in zip(qvec, v))
                scored.append((dot, pid, pl_str))
            top = heapq.nlargest(top_k, scored, key=lambda x: x[0])
            vec_latencies.append(time.perf_counter() - ts)
            if any(pid == ids[qi] for _, pid, _ in top):
                vec_hits_ok += 1

        # Scoped graph 1-hop traversal: load/scan JSON store
        graph_limit = max(100, (scale // max(1, num_users)) + 16)
        graph_latencies: List[float] = []
        graph_hits_ok = 0
        for qi in query_indices:
            uid = payloads[qi]["user_id"]
            ent = f"entity_{qi % max(5, num_users)}"
            ts = time.perf_counter()
            with open(graph_path, "r", encoding="utf-8") as fh:
                loaded = json.load(fh)
            rels = [
                r
                for r in loaded.get(uid, [])
                if r["source"] == ent or r["destination"] == ent
            ][:graph_limit]
            graph_latencies.append(time.perf_counter() - ts)
            if any(r["destination"] == f"target_{qi}" for r in rels):
                graph_hits_ok += 1

        conn.close()
        disk_bytes = _dir_size_bytes(tmpdir)
        return {
            "engine": "2-Store Baseline (SQLite+JSON)",
            "scale": scale,
            "ingest_s": round(ingest_s, 3),
            "vec_p50_ms": round(_percentile_ms(vec_latencies, 50), 3),
            "vec_p95_ms": round(_percentile_ms(vec_latencies, 95), 3),
            "vec_recall_pct": round(100.0 * vec_hits_ok / max(1, ops), 1),
            "graph_p50_ms": round(_percentile_ms(graph_latencies, 50), 3),
            "graph_p95_ms": round(_percentile_ms(graph_latencies, 95), 3),
            "graph_hit_pct": round(100.0 * graph_hits_ok / max(1, ops), 1),
            "peak_rss_mib": round(_self_peak_rss_mib(), 2),
            "disk_uncompacted_mib": round(disk_bytes / (1024 * 1024), 2),
            "disk_wal_excl_mib": round(disk_bytes / (1024 * 1024), 2),
            "disk_compacted_mib": round(disk_bytes / (1024 * 1024), 2),
            "compact_ms": 0.0,
        }
    finally:
        shutil.rmtree(tmpdir, ignore_errors=True)


def _qdrant_request(
    conn: http.client.HTTPConnection,
    method: str,
    path: str,
    body: Optional[Dict[str, Any]] = None,
) -> Dict[str, Any]:
    headers = {"Accept": "application/json"}
    raw_body: Optional[bytes] = None
    if body is not None:
        raw_body = json.dumps(body, separators=(",", ":")).encode("utf-8")
        headers["Content-Type"] = "application/json"
    conn.request(method, path, body=raw_body, headers=headers)
    resp = conn.getresponse()
    data = resp.read()
    if resp.status < 200 or resp.status >= 300:
        raise RuntimeError(
            f"Qdrant {method} {path} failed ({resp.status}): {data.decode('utf-8', errors='replace')}"
        )
    if not data:
        return {}
    return json.loads(data.decode("utf-8"))


def _run_qdrant_json_benchmark(
    qdrant_image: str,
    qdrant_port: int,
    scale: int,
    dims: int,
    ops: int,
    top_k: int,
    ids: List[str],
    vectors: List[List[float]],
    payloads: List[Dict[str, Any]],
    edges: List[Tuple[str, Dict[str, Any]]],
    num_users: int,
) -> Dict[str, Any]:
    """2-Store comparison: ephemeral Qdrant Docker container + local JSON adjacency graph."""
    if not shutil.which("docker"):
        raise RuntimeError("--with-qdrant requires `docker` in PATH")
    tmpdir = tempfile.mkdtemp(prefix=f"bench_mem0_qdrant_{scale}_")
    qdrant_storage = os.path.join(tmpdir, "qdrant_storage")
    os.makedirs(qdrant_storage, exist_ok=True)
    graph_path = os.path.join(tmpdir, "graph.json")
    container_name = f"bench_mem0_qdrant_{scale}_{os.getpid()}_{qdrant_port}"
    conn: Optional[http.client.HTTPConnection] = None

    try:
        subprocess.run(
            [
                "docker",
                "run",
                "-d",
                "--name",
                container_name,
                "-p",
                f"127.0.0.1:{qdrant_port}:6333",
                "-v",
                f"{qdrant_storage}:/qdrant/storage",
                qdrant_image,
            ],
            check=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )

        # Wait for Qdrant REST API readiness
        deadline = time.monotonic() + 30.0
        ready = False
        while time.monotonic() < deadline:
            try:
                probe = http.client.HTTPConnection("127.0.0.1", qdrant_port, timeout=2.0)
                probe.request("GET", "/readyz")
                r = probe.getresponse()
                r.read()
                probe.close()
                if r.status == 200:
                    ready = True
                    break
            except Exception:
                time.sleep(0.1)
        if not ready:
            raise RuntimeError(f"Qdrant container {container_name} did not become ready on port {qdrant_port}")

        conn = http.client.HTTPConnection("127.0.0.1", qdrant_port, timeout=60.0)
        col_name = "bench_mem0"
        _qdrant_request(
            conn,
            "PUT",
            f"/collections/{col_name}",
            {"vectors": {"size": dims, "distance": "Cosine"}},
        )
        _qdrant_request(
            conn,
            "PUT",
            f"/collections/{col_name}/index?wait=true",
            {"field_name": "user_id", "field_schema": "keyword"},
        )

        t0 = time.perf_counter()
        batch_size = 500
        for start in range(0, scale, batch_size):
            end = min(start + batch_size, scale)
            pts = []
            for i in range(start, end):
                pl = dict(payloads[i])
                pl["orig_id"] = ids[i]
                pts.append({"id": i, "vector": vectors[i], "payload": pl})
            _qdrant_request(
                conn,
                "PUT",
                f"/collections/{col_name}/points?wait=true",
                {"points": pts},
            )

        # Store 2: local JSON adjacency graph persisted to disk
        adj: Dict[str, List[Dict[str, Any]]] = {}
        for uid, rel in edges:
            adj.setdefault(uid, []).append(rel)
        with open(graph_path, "w", encoding="utf-8") as fh:
            json.dump(adj, fh, separators=(",", ":"))
        ingest_s = time.perf_counter() - t0

        rng = random.Random(100 + scale)
        query_indices = [rng.randrange(scale) for _ in range(ops)]

        # Filtered top-k vector search against Qdrant REST API
        vec_latencies: List[float] = []
        vec_hits_ok = 0
        for qi in query_indices:
            uid = payloads[qi]["user_id"]
            ts = time.perf_counter()
            resp = _qdrant_request(
                conn,
                "POST",
                f"/collections/{col_name}/points/search",
                {
                    "vector": vectors[qi],
                    "limit": top_k,
                    "with_payload": True,
                    "filter": {"must": [{"key": "user_id", "match": {"value": uid}}]},
                },
            )
            vec_latencies.append(time.perf_counter() - ts)
            hits = resp.get("result", [])
            if any(
                h.get("id") == qi or h.get("payload", {}).get("orig_id") == ids[qi]
                for h in hits
            ) and all(h.get("payload", {}).get("user_id") == uid for h in hits):
                vec_hits_ok += 1

        # Scoped graph 1-hop traversal against local JSON graph store
        graph_limit = max(100, (scale // max(1, num_users)) + 16)
        graph_latencies: List[float] = []
        graph_hits_ok = 0
        for qi in query_indices:
            uid = payloads[qi]["user_id"]
            ent = f"entity_{qi % max(5, num_users)}"
            ts = time.perf_counter()
            with open(graph_path, "r", encoding="utf-8") as fh:
                loaded = json.load(fh)
            rels = [
                r
                for r in loaded.get(uid, [])
                if r["source"] == ent or r["destination"] == ent
            ][:graph_limit]
            graph_latencies.append(time.perf_counter() - ts)
            if any(r["destination"] == f"target_{qi}" for r in rels):
                graph_hits_ok += 1

        qdrant_mem_mib = _docker_container_mem_mib(container_name)
        graph_rss_mib = _self_peak_rss_mib()
        conn.close()
        conn = None

        subprocess.run(
            ["docker", "stop", "-t", "10", container_name],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            check=False,
        )
        disk_bytes = _dir_size_bytes(tmpdir)

        return {
            "engine": "Qdrant (Docker) + JSON Graph",
            "scale": scale,
            "ingest_s": round(ingest_s, 3),
            "vec_p50_ms": round(_percentile_ms(vec_latencies, 50), 3),
            "vec_p95_ms": round(_percentile_ms(vec_latencies, 95), 3),
            "vec_recall_pct": round(100.0 * vec_hits_ok / max(1, ops), 1),
            "graph_p50_ms": round(_percentile_ms(graph_latencies, 50), 3),
            "graph_p95_ms": round(_percentile_ms(graph_latencies, 95), 3),
            "graph_hit_pct": round(100.0 * graph_hits_ok / max(1, ops), 1),
            "peak_rss_mib": round(qdrant_mem_mib + graph_rss_mib, 2),
            "qdrant_container_mem_mib": round(qdrant_mem_mib, 2),
            "disk_uncompacted_mib": round(disk_bytes / (1024 * 1024), 2),
            "disk_wal_excl_mib": round(disk_bytes / (1024 * 1024), 2),
            "disk_compacted_mib": round(disk_bytes / (1024 * 1024), 2),
            "compact_ms": 0.0,
        }
    finally:
        if conn is not None:
            try:
                conn.close()
            except Exception:
                pass
        subprocess.run(
            ["docker", "rm", "-f", container_name],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            check=False,
        )
        shutil.rmtree(tmpdir, ignore_errors=True)


def _print_table(results: List[Dict[str, Any]]) -> None:
    headers = [
        "Engine",
        "Scale",
        "Ingest(s)",
        "Vec p50/p95(ms)",
        "Vec Hit%",
        "Graph p50/p95(ms)",
        "Graph Hit%",
        "Peak RSS(MiB)",
        "Disk Uncmp/WAL-Excl/Cmp(MiB)",
        "Compact(ms)",
    ]
    print("| " + " | ".join(headers) + " |")
    print("|" + "|".join(["---"] * len(headers)) + "|")
    for r in results:
        row = [
            r["engine"],
            str(r["scale"]),
            f"{r['ingest_s']:.3f}",
            f"{r['vec_p50_ms']:.2f} / {r['vec_p95_ms']:.2f}",
            f"{r['vec_recall_pct']:.1f}%",
            f"{r['graph_p50_ms']:.2f} / {r['graph_p95_ms']:.2f}",
            f"{r['graph_hit_pct']:.1f}%",
            f"{r['peak_rss_mib']:.1f}",
            f"{r['disk_uncompacted_mib']:.2f} / {r['disk_wal_excl_mib']:.2f} / {r['disk_compacted_mib']:.2f}",
            f"{r['compact_ms']:.1f}",
        ]
        print("| " + " | ".join(row) + " |")


def main() -> int:
    parser = argparse.ArgumentParser(description="TreeDB Unified vs 2-Store mem0 Benchmark")
    parser.add_argument("--scales", default="1000,10000", help="Comma-separated point/edge counts (e.g. 1000,10000,50000)")
    parser.add_argument("--dims", type=int, default=128, help="Vector dimensionality (default: 128)")
    parser.add_argument("--ops", type=int, default=50, help="Measured query operations per workload (default: 50)")
    parser.add_argument("--top-k", type=int, default=5, help="Top-k vector search limit (default: 5)")
    parser.add_argument("--binary", default="", help="Path to treedb-repo-mcp binary")
    parser.add_argument("--json-out", default="", help="Optional path to write JSON benchmark results")
    parser.add_argument(
        "--with-qdrant",
        action="store_true",
        help="Also run ephemeral Qdrant Docker container + local JSON graph comparison",
    )
    parser.add_argument(
        "--qdrant-image",
        default="qdrant/qdrant:latest",
        help="Docker image for --with-qdrant (default: qdrant/qdrant:latest)",
    )
    parser.add_argument(
        "--qdrant-port",
        type=int,
        default=16333,
        help="Host port for --with-qdrant REST API (default: 16333)",
    )
    args = parser.parse_args()

    binary = _resolve_binary(args.binary)
    scales = [int(s.strip()) for s in args.scales.split(",") if s.strip()]
    results: List[Dict[str, Any]] = []

    for scale in scales:
        ids, vectors, payloads, edges, num_users = _make_dataset(scale, args.dims)
        results.append(
            _run_treedb_benchmark(
                binary, scale, args.dims, args.ops, args.top_k, ids, vectors, payloads, edges, num_users
            )
        )
        results.append(
            _run_sqlite_json_baseline(
                scale, args.dims, args.ops, args.top_k, ids, vectors, payloads, edges, num_users
            )
        )
        if args.with_qdrant:
            results.append(
                _run_qdrant_json_benchmark(
                    args.qdrant_image,
                    args.qdrant_port,
                    scale,
                    args.dims,
                    args.ops,
                    args.top_k,
                    ids,
                    vectors,
                    payloads,
                    edges,
                    num_users,
                )
            )

    _print_table(results)
    if args.json_out:
        with open(args.json_out, "w", encoding="utf-8") as fh:
            json.dump(results, fh, indent=2)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
