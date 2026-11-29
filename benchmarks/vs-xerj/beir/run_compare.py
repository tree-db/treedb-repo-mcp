#!/usr/bin/env python3
"""Head-to-head benchmark runner for Bench Node 3 (#32 — Away Game Pt 3):
BEIR Public Retrieval (SciFact, NFCorpus, FiQA-2018) comparing:
  - XERJ v1.0.0-rc.105 (BM25 multi_match + shared-embedder proxy Hybrid RRF & Vector)
  - WAL-on treedb-repo-mcp (--durability-profile command_wal_durable; BM25F + shared-embedder Hybrid & Vector)

Both engines use the exact same local OpenAI-compatible BAAI/bge-m3 GPU server
(--embed-dims 1024, --embed-max-tokens 8192) for the hybrid/vector arm, and
every dataset is verified for 100% document-count parity and scored with
`pytrec_eval` (`ndcg_cut_10`, `recall_10`).
"""

from __future__ import annotations

import argparse
import collections
import hashlib
import json
import os
import platform
import re
import shutil
import statistics
import subprocess
import threading
import time
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any

import pytrec_eval


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def check_not_tmpfs(work_dir: Path) -> str:
    work_dir.mkdir(parents=True, exist_ok=True)
    out = subprocess.check_output(["df", "-T", str(work_dir)], text=True).splitlines()
    fs_type = out[-1].split()[1] if len(out) >= 2 else "unknown"
    if fs_type == "tmpfs":
        raise SystemExit(f"ERROR: work_dir {work_dir} is on tmpfs; must be on real disk")
    return fs_type


def du_bytes(root: Path, exclude_fn=None) -> int:
    total = 0
    if not root.exists():
        return 0
    for dirpath, dirnames, filenames in os.walk(root):
        dp = Path(dirpath)
        if exclude_fn is not None:
            dirnames[:] = [d for d in dirnames if not exclude_fn(dp / d, True)]
        for fn in filenames:
            p = dp / fn
            if exclude_fn is not None and exclude_fn(p, False):
                continue
            try:
                total += p.lstat().st_size
            except OSError:
                pass
    return total


def read_proc_status(pid: int) -> dict[str, int]:
    out = {"vm_rss_kb": 0, "vm_hwm_kb": 0}
    try:
        with open(f"/proc/{pid}/status", "r", encoding="utf-8", errors="replace") as f:
            for line in f:
                if line.startswith("VmRSS:"):
                    out["vm_rss_kb"] = int(line.split()[1])
                elif line.startswith("VmHWM:"):
                    out["vm_hwm_kb"] = int(line.split()[1])
    except OSError:
        pass
    return out


class PeakRSSMonitor:
    def __init__(self, pids: list[int], interval_s: float = 0.25) -> None:
        self._pids = list(pids)
        self._interval = interval_s
        self._stop = threading.Event()
        self.peak_by_pid: dict[int, int] = {}
        self._thread = threading.Thread(target=self._run, daemon=True)

    def start(self) -> None:
        self._thread.start()

    def stop(self) -> dict[int, float]:
        self._stop.set()
        self._thread.join(timeout=2.0)
        return {pid: round(kb / 1024.0, 2) for pid, kb in self.peak_by_pid.items()}

    def _run(self) -> None:
        while not self._stop.is_set():
            for pid in list(self._pids):
                st = read_proc_status(pid)
                h = max(st["vm_rss_kb"], st["vm_hwm_kb"])
                if h > self.peak_by_pid.get(pid, 0):
                    self.peak_by_pid[pid] = h
            self._stop.wait(self._interval)


def percentile(values: list[float], p: float) -> float:
    if not values:
        return 0.0
    xs = sorted(values)
    idx = min(len(xs) - 1, max(0, int(round((p / 100.0) * (len(xs) - 1)))))
    return round(xs[idx], 3)


def summarize_latencies(ms_list: list[float]) -> dict[str, Any]:
    if not ms_list:
        return {"count": 0, "p50_ms": 0.0, "p95_ms": 0.0, "p99_ms": 0.0, "max_ms": 0.0, "mean_ms": 0.0}
    return {
        "count": len(ms_list),
        "p50_ms": percentile(ms_list, 50),
        "p95_ms": percentile(ms_list, 95),
        "p99_ms": percentile(ms_list, 99),
        "max_ms": round(max(ms_list), 3),
        "mean_ms": round(statistics.fmean(ms_list), 3),
    }


def wait_http_ok(url: str, timeout_s: float = 120.0) -> float:
    t0 = time.perf_counter()
    deadline = t0 + timeout_s
    while time.perf_counter() < deadline:
        try:
            with urllib.request.urlopen(url, timeout=1.0) as resp:
                if resp.status == 200:
                    return round(time.perf_counter() - t0, 3)
        except Exception:
            time.sleep(0.05)
    raise RuntimeError(f"Timed out waiting for {url} after {timeout_s}s")


def terminate_proc(proc: subprocess.Popen) -> None:
    if proc.poll() is not None:
        return
    proc.terminate()
    try:
        proc.wait(timeout=30)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait(timeout=10)


def get_embed_health(embed_base_url: str) -> dict[str, Any]:
    root = embed_base_url.rstrip("/")
    if root.endswith("/v1/embeddings"):
        root = root[:-len("/v1/embeddings")]
    elif root.endswith("/v1"):
        root = root[:-len("/v1")]
    with urllib.request.urlopen(f"{root}/health", timeout=10.0) as resp:
        return json.loads(resp.read().decode("utf-8"))


class MCPHTTPClient:
    def __init__(self, url: str) -> None:
        self.url = url
        self._id = 0
        self._session_id: str | None = None
        self._init()

    def _post(self, body: dict[str, Any]) -> dict[str, Any]:
        data = json.dumps(body).encode("utf-8")
        headers = {"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
        if self._session_id:
            headers["Mcp-Session-Id"] = self._session_id
        req = urllib.request.Request(self.url, data=data, headers=headers, method="POST")
        with urllib.request.urlopen(req, timeout=120.0) as resp:
            sid = resp.headers.get("Mcp-Session-Id")
            if sid:
                self._session_id = sid
            raw = resp.read().decode("utf-8", errors="replace").strip()
        if raw.startswith("data:"):
            lines = [ln[5:].strip() for ln in raw.splitlines() if ln.startswith("data:")]
            raw = lines[-1] if lines else "{}"
        return json.loads(raw) if raw else {}

    def _init(self) -> None:
        self._id += 1
        self._post({
            "jsonrpc": "2.0",
            "id": self._id,
            "method": "initialize",
            "params": {
                "protocolVersion": "2025-03-26",
                "capabilities": {},
                "clientInfo": {"name": "vs-xerj-beir", "version": "1.0"},
            },
        })

    def call_tool(self, name: str, arguments: dict[str, Any]) -> dict[str, Any]:
        self._id += 1
        resp = self._post({
            "jsonrpc": "2.0",
            "id": self._id,
            "method": "tools/call",
            "params": {"name": name, "arguments": arguments},
        })
        if "error" in resp:
            raise RuntimeError(f"MCP error: {resp['error']}")
        res = resp.get("result", {})
        if res.get("isError"):
            raise RuntimeError(f"MCP tool error: {res}")
        if isinstance(res.get("structuredContent"), dict):
            return res["structuredContent"]
        for item in res.get("content", []):
            if item.get("type") == "text":
                return json.loads(item["text"])
        return res


def load_beir_dataset(ds_dir: Path) -> tuple[list[dict[str, str]], dict[str, str], dict[str, dict[str, int]]]:
    docs: list[dict[str, str]] = []
    with (ds_dir / "corpus.jsonl").open("r", encoding="utf-8") as f:
        for line in f:
            if not line.strip():
                continue
            d = json.loads(line)
            docs.append({
                "_id": str(d["_id"]),
                "title": str(d.get("title") or ""),
                "text": str(d.get("text") or ""),
            })
    queries: dict[str, str] = {}
    with (ds_dir / "queries.jsonl").open("r", encoding="utf-8") as f:
        for line in f:
            if not line.strip():
                continue
            d = json.loads(line)
            queries[str(d["_id"])] = str(d["text"])
    qrels: dict[str, dict[str, int]] = collections.defaultdict(dict)
    with (ds_dir / "qrels" / "test.tsv").open("r", encoding="utf-8") as f:
        for i, line in enumerate(f):
            if i == 0 or not line.strip():
                continue
            parts = line.rstrip("\n").split("\t")
            qrels[str(parts[0])][str(parts[1])] = int(parts[2])
    return docs, queries, dict(qrels)


def materialize_markdown_corpus(docs: list[dict[str, str]], out_dir: Path) -> tuple[dict[str, str], int, int]:
    """Write every BEIR document as one .md file (`docs/<bucket>/<safe_id>.md`) for 100% parity.

    Returns (rel_to_doc_id, total_bytes, empty_docs_count).
    """
    if out_dir.exists():
        shutil.rmtree(out_dir)
    out_dir.mkdir(parents=True)
    rel_to_doc_id: dict[str, str] = {}
    total_bytes = 0
    empty_docs = 0
    for idx, d in enumerate(docs):
        doc_id = d["_id"]
        safe = re.sub(r"[^A-Za-z0-9_.-]+", "_", doc_id).strip(".") or f"doc_{idx}"
        # Bucket into 256 subdirs for fast filesystem ops on 57k FiQA docs.
        bucket = f"b{idx % 256:03d}"
        bdir = out_dir / "docs" / bucket
        bdir.mkdir(parents=True, exist_ok=True)
        fname = f"{idx:06d}__{safe}.md"
        rel = f"docs/{bucket}/{fname}"
        title = d["title"].strip()
        text = d["text"].strip()
        if title and text:
            content = f"# {title}\n\n{text}\n"
        elif title:
            content = f"# {title}\n"
        elif text:
            content = f"{text}\n"
        else:
            content = " \n"
            empty_docs += 1
        p = out_dir / rel
        raw = content.encode("utf-8")
        p.write_bytes(raw)
        total_bytes += len(raw)
        rel_to_doc_id[rel] = doc_id
    return rel_to_doc_id, total_bytes, empty_docs


def evaluate_run(qrels: dict[str, dict[str, int]], run: dict[str, dict[str, float]]) -> dict[str, Any]:
    evaluator = pytrec_eval.RelevanceEvaluator(qrels, {"ndcg_cut_10", "recall_10"})
    res = evaluator.evaluate(run)
    ndcg_vals = [v.get("ndcg_cut_10", 0.0) for v in res.values()]
    rec_vals = [v.get("recall_10", 0.0) for v in res.values()]
    empty = sum(1 for qid in qrels if not run.get(qid))
    return {
        "queries_evaluated": len(res),
        "empty_queries": empty,
        "ndcg_at_10": round(statistics.fmean(ndcg_vals), 4) if ndcg_vals else 0.0,
        "recall_at_10": round(statistics.fmean(rec_vals), 4) if rec_vals else 0.0,
    }


def benchmark_query_embedding_baseline(embed_base_url: str, model: str, queries: dict[str, str], qrels: dict[str, dict[str, int]]) -> dict[str, Any]:
    """Measure standalone single-query embedding latency on the shared GPU endpoint."""
    endpoint = embed_base_url.rstrip("/")
    if not endpoint.endswith("/embeddings"):
        endpoint = f"{endpoint}/embeddings"
    lat_ms = []
    for qid in qrels:
        q = queries[qid]
        body = json.dumps({"model": model, "input": [q]}).encode("utf-8")
        req = urllib.request.Request(endpoint, data=body, headers={"Content-Type": "application/json"}, method="POST")
        t0 = time.perf_counter()
        with urllib.request.urlopen(req, timeout=30.0) as resp:
            _ = resp.read()
        lat_ms.append((time.perf_counter() - t0) * 1000.0)
    return summarize_latencies(lat_ms)


def http_json(url: str, method: str = "GET", body: Any = None, content_type: str = "application/json", timeout: float = 180.0) -> dict[str, Any]:
    data = body if isinstance(body, (bytes, type(None))) else json.dumps(body).encode("utf-8")
    req = urllib.request.Request(url, data=data, method=method, headers={"Content-Type": content_type})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8", errors="replace")
            return json.loads(raw) if raw.strip() else {}
    except urllib.error.HTTPError as e:
        return {"_err": e.code, "body": e.read().decode("utf-8", errors="replace")[:500]}


def run_xerj_beir(
    xerj_bin: Path,
    ds_name: str,
    arm: str,  # "lexical" or "hybrid"
    docs: list[dict[str, str]],
    queries: dict[str, str],
    qrels: dict[str, dict[str, int]],
    corpus_bytes: int,
    work_dir: Path,
    port: int,
    embed_base_url: str,
    embed_model: str,
    embed_p50_ms: float,
) -> dict[str, Any]:
    tag = f"{ds_name}-{arm}"
    data_dir = work_dir / f"data-xerj-{tag}"
    home_dir = work_dir / f"home-xerj-{tag}"
    shutil.rmtree(data_dir, ignore_errors=True)
    shutil.rmtree(home_dir, ignore_errors=True)
    data_dir.mkdir(parents=True)
    home_dir.mkdir(parents=True)

    url = f"http://127.0.0.1:{port}"
    env = dict(os.environ, HOME=str(home_dir), XERJ_DISABLE_FEEDBACK="true")
    env.pop("XERJ_API_KEY", None)

    cfg_path = work_dir / f"xerj-{tag}.toml"
    cmd_extra: list[str] = []
    if arm == "hybrid":
        endpoint = embed_base_url.rstrip("/")
        if not endpoint.endswith("/embeddings"):
            endpoint = f"{endpoint}/embeddings"
        cfg_path.write_text(
            f'[embedding]\nmode = "proxy"\ndefault_endpoint = "{endpoint}"\ndefault_model = "{embed_model}"\n',
            encoding="utf-8",
        )
        cmd_extra = ["--config", str(cfg_path), "--embed-mode", "proxy"]
    else:
        cmd_extra = ["--embed-mode", "lexical"]

    ver = subprocess.check_output([str(xerj_bin), "--version"], text=True).strip()
    srv_log = work_dir / f"xerj-{tag}.log"
    if srv_log.exists():
        srv_log.unlink()

    def start_server() -> tuple[subprocess.Popen, float, Any]:
        lf = srv_log.open("ab")
        proc = None
        try:
            proc = subprocess.Popen(
                [str(xerj_bin), "--insecure", "--data-dir", str(data_dir), "--port", str(port), "--disable-feedback", *cmd_extra],
                env=env,
                stdout=lf,
                stderr=lf,
            )
            boot_s = wait_http_ok(f"{url}/_cluster/health", timeout_s=120.0)
            return proc, boot_s, lf
        except Exception:
            if proc is not None:
                terminate_proc(proc)
            lf.close()
            raise

    emb_before = get_embed_health(embed_base_url) if arm == "hybrid" else {}
    srv, _, srv_lf = start_server()
    try:
        idx = f"beir_{ds_name}"
        if arm == "hybrid":
            mapping = {
                "mappings": {
                    "properties": {
                        "title": {"type": "text"},
                        "text": {"type": "text"},
                        "body": {"type": "semantic_text"},
                    }
                }
            }
        else:
            mapping = {
                "mappings": {
                    "properties": {
                        "title": {"type": "text"},
                        "text": {"type": "text"},
                    }
                }
            }
        r_create = http_json(f"{url}/{idx}", method="PUT", body=mapping)
        if "_err" in r_create:
            raise RuntimeError(f"xerj PUT /{idx} failed: {r_create}")

        ingest_pid = srv.pid
        mon = PeakRSSMonitor([ingest_pid])
        mon.start()
        try:
            t0 = time.perf_counter()
            batch_size = 64 if arm == "hybrid" else 200
            retries_429 = 0
            for i in range(0, len(docs), batch_size):
                lines = []
                for d in docs[i:i + batch_size]:
                    lines.append(json.dumps({"index": {"_index": idx, "_id": d["_id"]}}))
                    if arm == "hybrid":
                        body_txt = f"{d['title']}. {d['text']}" if d["title"] else d["text"]
                        lines.append(json.dumps({"title": d["title"], "text": d["text"], "body": body_txt}))
                    else:
                        lines.append(json.dumps({"title": d["title"], "text": d["text"]}))
                payload = ("\n".join(lines) + "\n").encode("utf-8")
                last_r: dict[str, Any] = {}
                for _ in range(60):
                    last_r = http_json(f"{url}/_bulk", method="POST", body=payload, content_type="application/x-ndjson", timeout=300.0)
                    throttled = last_r.get("_err") == 429 or (
                        last_r.get("errors")
                        and any(next(iter(it.values())).get("status") == 429 for it in last_r.get("items", []))
                    )
                    if not throttled:
                        break
                    retries_429 += 1
                    time.sleep(2.0)
                if last_r.get("errors") or "_err" in last_r:
                    raise RuntimeError(f"xerj bulk error ({tag}) at offset {i}: {str(last_r)[:400]}")

            http_json(f"{url}/{idx}/_refresh", method="POST", body=b"")
            http_json(f"{url}/_flush", method="POST", body=b"")
            ingest_s = round(time.perf_counter() - t0, 3)
        finally:
            peaks = mon.stop()

        cnt = http_json(f"{url}/{idx}/_count", method="GET")
        indexed_docs = int(cnt.get("count", 0))
        if indexed_docs != len(docs):
            raise RuntimeError(f"XERJ parity mismatch on {tag}: indexed={indexed_docs} != expected={len(docs)}")

        terminate_proc(srv)
        srv_lf.close()

        wal_incl = du_bytes(data_dir)
        wal_excl = du_bytes(
            data_dir,
            exclude_fn=lambda p, is_dir: (not is_dir and p.name.endswith(".wal")) or (is_dir and p.name == "wal"),
        )

        srv, cold_restart_s, srv_lf = start_server()

        def run_query_arm(qtype: str) -> dict[str, Any]:
            run_dict: dict[str, dict[str, float]] = {}
            e2e_ms: list[float] = []
            took_ms: list[float] = []
            errors = 0
            for qid in qrels:
                q = queries[qid]
                bm = {"multi_match": {"query": q, "fields": ["title", "text"]}}
                sem = {"semantic": {"field": "body", "query": q}}
                if qtype == "bm25":
                    qbody = {"size": 100, "_source": False, "query": bm}
                elif qtype == "vector":
                    qbody = {"size": 100, "_source": False, "query": sem}
                else:
                    qbody = {"size": 100, "_source": False, "query": {"hybrid": {"queries": [{"query": bm}, {"query": sem}], "fusion": "rrf"}}}
                qt0 = time.perf_counter()
                res = http_json(f"{url}/{idx}/_search?request_cache=false", method="POST", body=qbody, timeout=60.0)
                e2e_ms.append((time.perf_counter() - qt0) * 1000.0)
                if "_err" in res:
                    errors += 1
                    run_dict[qid] = {}
                    continue
                if isinstance(res.get("took"), (int, float)):
                    took_ms.append(float(res["took"]))
                hits = res.get("hits", {}).get("hits", [])
                qscores: dict[str, float] = {}
                for rank, h in enumerate(hits):
                    did = str(h["_id"])
                    raw_sc = h.get("_score")
                    sc = float(raw_sc) if raw_sc is not None else (1.0 / (rank + 1))
                    if did not in qscores or sc > qscores[did]:
                        qscores[did] = sc
                run_dict[qid] = qscores

            metrics = evaluate_run(qrels, run_dict)
            lat_e2e = summarize_latencies(e2e_ms)
            lat_srv = summarize_latencies(took_ms)
            eng_p50 = round(max(0.0, lat_srv["p50_ms"] - (embed_p50_ms if qtype != "bm25" else 0.0)), 3)
            return {
                **metrics,
                "errors": errors,
                "e2e_latency": lat_e2e,
                "server_took": lat_srv,
                "est_engine_p50_ms": eng_p50,
            }

        results_by_mode: dict[str, Any] = {}
        if arm == "lexical":
            results_by_mode["bm25"] = run_query_arm("bm25")
        else:
            results_by_mode["hybrid"] = run_query_arm("hybrid")
            results_by_mode["vector"] = run_query_arm("vector")

        post_st = read_proc_status(srv.pid)
        emb_after = get_embed_health(embed_base_url) if arm == "hybrid" else {}
        denom_bytes = max(corpus_bytes, 1)
        return {
            "engine": "xerj",
            "dataset": ds_name,
            "arm": arm,
            "version": ver,
            "binary_sha256": sha256_file(xerj_bin),
            "docs_expected": len(docs),
            "docs_indexed": indexed_docs,
            "parity_ok": indexed_docs == len(docs),
            "ingest_s": ingest_s,
            "ingest_docs_s": round(len(docs) / ingest_s, 1) if ingest_s > 0 else 0.0,
            "retries_429": retries_429,
            "disk_wal_excl_bytes": wal_excl,
            "disk_wal_incl_bytes": wal_incl,
            "disk_ratio_wal_excl": round(wal_excl / denom_bytes, 3),
            "disk_ratio_wal_incl": round(wal_incl / denom_bytes, 3),
            "peak_ingest_rss_mb": peaks.get(ingest_pid),
            "cold_restart_s": cold_restart_s,
            "post_query_rss_mb": round(post_st["vm_rss_kb"] / 1024.0, 2),
            "embed_texts_delta": (emb_after.get("texts_embedded", 0) - emb_before.get("texts_embedded", 0)) if arm == "hybrid" else 0,
            "modes": results_by_mode,
        }
    finally:
        terminate_proc(srv)
        if not srv_lf.closed:
            srv_lf.close()


def run_treedb_beir(
    treedb_bin: Path,
    ds_name: str,
    arm: str,  # "lexical" or "hybrid"
    md_dir: Path,
    rel_to_doc_id: dict[str, str],
    expected_docs: int,
    empty_docs: int,
    queries: dict[str, str],
    qrels: dict[str, dict[str, int]],
    corpus_bytes: int,
    work_dir: Path,
    port: int,
    embed_base_url: str,
    embed_model: str,
    embed_p50_ms: float,
) -> dict[str, Any]:
    tag = f"{ds_name}-{arm}"
    data_dir = work_dir / f"data-treedb-{tag}"
    shutil.rmtree(data_dir, ignore_errors=True)
    data_dir.mkdir(parents=True)

    ver = subprocess.check_output([str(treedb_bin), "version"], text=True).strip()
    embed_flags: list[str] = []
    if arm == "hybrid":
        base_v1 = embed_base_url.rstrip("/")
        if base_v1.endswith("/embeddings"):
            base_v1 = base_v1[:-len("/embeddings")]
        embed_flags = [
            "--embed-provider", "openai_compat",
            "--embed-url", base_v1,
            "--embed-model", embed_model,
            "--embed-dims", "1024",
            "--embed-max-tokens", "8192",
            "--chunk-size", "3000",
            "--embed-encoding-format", "base64",
            "--embed-vector-mode", "quantized_rerank",
        ]

    emb_before = get_embed_health(embed_base_url) if arm == "hybrid" else {}
    env = dict(os.environ, OPENAI_API_KEY="local-benchmark-key")
    sync_cmd = [
        str(treedb_bin), "sync",
        "--repo", str(md_dir),
        "--data-dir", str(data_dir),
        "--no-github",
        "--durability-profile", "command_wal_durable",
        *embed_flags,
    ]
    t0 = time.perf_counter()
    sync_proc = subprocess.Popen(sync_cmd, env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    mon = PeakRSSMonitor([sync_proc.pid])
    mon.start()
    try:
        sync_out, sync_err = sync_proc.communicate()
        ingest_s = round(time.perf_counter() - t0, 3)
    except BaseException:
        terminate_proc(sync_proc)
        raise
    finally:
        peaks = mon.stop()
    if sync_proc.returncode != 0:
        raise RuntimeError(f"treedb sync ({tag}) failed rc={sync_proc.returncode}: {sync_out[-400:]}\n{sync_err[-400:]}")

    treedb_dir = data_dir / "treedb"
    wal_incl = du_bytes(treedb_dir)
    wal_excl = du_bytes(
        treedb_dir,
        exclude_fn=lambda p, is_dir: (
            (is_dir and (p.name == "wal" or p.name.startswith("command_wal")))
            or (not is_dir and (p.name.endswith(".wal") or p.name.startswith("command_wal")))
        ),
    )

    http_addr = f"127.0.0.1:{port}"
    srv_log = work_dir / f"treedb-{tag}.log"
    lf = srv_log.open("wb")
    daemon = None
    try:
        daemon = subprocess.Popen(
            [
                str(treedb_bin), "daemon",
                "--repo", str(md_dir),
                "--data-dir", str(data_dir),
                "--http", http_addr,
                "--no-github",
                "--git-poll", "0",
                "--maintain-interval", "0",
                "--skip-initial-sync",
                "--no-watch",
                "--durability-profile", "command_wal_durable",
                *embed_flags,
            ],
            env=env,
            stdout=lf,
            stderr=lf,
        )
        cold_restart_s = wait_http_ok(f"http://{http_addr}/health", timeout_s=120.0)
        with urllib.request.urlopen(f"http://{http_addr}/status", timeout=10.0) as resp:
            status_obj = json.loads(resp.read().decode("utf-8"))
        repo_state = status_obj.get("repo_sync_state") or {}
        files_indexed = int(repo_state.get("files_indexed") or 0)
        chunks_indexed = int(repo_state.get("chunks_indexed") or 0)
        expected_non_empty = expected_docs - empty_docs
        if files_indexed != expected_docs and files_indexed != expected_non_empty:
            raise RuntimeError(
                f"TreeDB parity mismatch on {tag}: files_indexed={files_indexed} != expected={expected_docs} (non_empty={expected_non_empty})"
            )

        client = MCPHTTPClient(f"http://{http_addr}/mcp")

        def run_query_arm(mode: str) -> dict[str, Any]:
            run_dict: dict[str, dict[str, float]] = {}
            e2e_ms: list[float] = []
            srv_ms: list[float] = []
            errors = 0
            for qid in qrels:
                q = queries[qid]
                qt0 = time.perf_counter()
                try:
                    res = client.call_tool("search_code", {"query": q, "mode": mode, "top_k": 30})
                except Exception:
                    errors += 1
                    e2e_ms.append((time.perf_counter() - qt0) * 1000.0)
                    run_dict[qid] = {}
                    continue
                e2e_ms.append((time.perf_counter() - qt0) * 1000.0)
                if isinstance(res.get("elapsed_ms"), (int, float)):
                    srv_ms.append(float(res["elapsed_ms"]))
                hits = res.get("hits") or []
                qscores: dict[str, float] = {}
                for rank, h in enumerate(hits):
                    rel = str(h.get("path") or "").lstrip("./")
                    did = rel_to_doc_id.get(rel)
                    if not did:
                        continue
                    raw_sc = h.get("score")
                    sc = float(raw_sc) if raw_sc is not None else (1.0 / (rank + 1))
                    if did not in qscores or sc > qscores[did]:
                        qscores[did] = sc
                run_dict[qid] = qscores

            metrics = evaluate_run(qrels, run_dict)
            lat_e2e = summarize_latencies(e2e_ms)
            lat_srv = summarize_latencies(srv_ms)
            eng_p50 = round(max(0.0, lat_srv["p50_ms"] - (embed_p50_ms if mode != "lexical" else 0.0)), 3)
            return {
                **metrics,
                "errors": errors,
                "e2e_latency": lat_e2e,
                "server_elapsed": lat_srv,
                "est_engine_p50_ms": eng_p50,
            }

        results_by_mode: dict[str, Any] = {}
        if arm == "lexical":
            results_by_mode["bm25f"] = run_query_arm("lexical")
        else:
            results_by_mode["hybrid"] = run_query_arm("hybrid")
            results_by_mode["vector"] = run_query_arm("vector")

        post_st = read_proc_status(daemon.pid)
        emb_after = get_embed_health(embed_base_url) if arm == "hybrid" else {}
        denom_bytes = max(corpus_bytes, 1)
        return {
            "engine": "treedb-repo-mcp",
            "dataset": ds_name,
            "arm": arm,
            "version": ver,
            "binary_sha256": sha256_file(treedb_bin),
            "docs_expected": expected_docs,
            "docs_non_empty": expected_non_empty,
            "empty_source_docs": empty_docs,
            "files_indexed": files_indexed,
            "chunks_indexed": chunks_indexed,
            "parity_ok": files_indexed in (expected_docs, expected_non_empty),
            "ingest_s": ingest_s,
            "ingest_docs_s": round(expected_docs / ingest_s, 1) if ingest_s > 0 else 0.0,
            "disk_wal_excl_bytes": wal_excl,
            "disk_wal_incl_bytes": wal_incl,
            "disk_ratio_wal_excl": round(wal_excl / denom_bytes, 3),
            "disk_ratio_wal_incl": round(wal_incl / denom_bytes, 3),
            "peak_ingest_rss_mb": peaks.get(sync_proc.pid, 0.0),
            "cold_restart_s": cold_restart_s,
            "post_query_rss_mb": round(post_st["vm_rss_kb"] / 1024.0, 2),
            "embed_texts_delta": (emb_after.get("texts_embedded", 0) - emb_before.get("texts_embedded", 0)) if arm == "hybrid" else 0,
            "modes": results_by_mode,
        }
    finally:
        if daemon is not None:
            terminate_proc(daemon)
        lf.close()


def format_markdown(rep: dict[str, Any]) -> str:
    def mib(b: int) -> str:
        return f"{b / (1024*1024):.2f} MiB"

    lines = [
        "# Bench Node 3 (#32): Away Game Pt 3 — BEIR Public Retrieval (SciFact, NFCorpus, FiQA)",
        "",
        f"- **Host:** `{rep['host']['hostname']}` ({rep['host']['machine']}, {rep['host']['cpus']} CPUs, filesystem `{rep['host']['fs_type']}`)",
        f"- **Shared Embedder:** `{rep['embedder']['model']}` (`{rep['embedder']['dims']}d`, `max_length={rep['embedder']['max_length']}`, CUDA `{rep['embedder']['device']}` at `{rep['embedder']['endpoint']}`)",
        "- **Scoring:** `pytrec_eval` (`ndcg_cut_10`, `recall_10`) with verified 100% non-empty document parity across both engines (see FiQA parity note).",
        "- **TreeDB Profile:** WAL-on (`--durability-profile command_wal_durable`), hybrid/vector via `--embed-encoding-format base64 --embed-vector-mode quantized_rerank`.",
        "- **XERJ Profile:** `xerj v1.0.0-rc.105` default lexical (`multi_match`) and `--embed-mode proxy` (`hybrid` RRF + `semantic`).",
        "",
        "## Quality Scorecard (`pytrec_eval` nDCG@10 / Recall@10)",
        "",
        "| Dataset (Docs / Test Q) | Arm | XERJ nDCG@10 | TreeDB nDCG@10 | XERJ Recall@10 | TreeDB Recall@10 | XERJ Empty Q | TreeDB Empty Q |",
        "| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |",
    ]
    for ds_name, ds in rep["datasets"].items():
        n_docs = ds["docs"]
        n_q = ds["test_queries"]
        lx = ds["lexical"]["xerj"]["modes"]["bm25"]
        lt = ds["lexical"]["treedb"]["modes"]["bm25f"]
        hx = ds["hybrid"]["xerj"]["modes"]["hybrid"]
        ht = ds["hybrid"]["treedb"]["modes"]["hybrid"]
        vx = ds["hybrid"]["xerj"]["modes"]["vector"]
        vt = ds["hybrid"]["treedb"]["modes"]["vector"]
        lines.append(f"| **{ds_name}** ({n_docs:,} / {n_q}) | Lexical BM25/BM25F | {lx['ndcg_at_10']:.4f} | {lt['ndcg_at_10']:.4f} | {lx['recall_at_10']:.4f} | {lt['recall_at_10']:.4f} | {lx['empty_queries']} | {lt['empty_queries']} |")
        lines.append(f"| **{ds_name}** ({n_docs:,} / {n_q}) | Shared `bge-m3` Hybrid | {hx['ndcg_at_10']:.4f} | {ht['ndcg_at_10']:.4f} | {hx['recall_at_10']:.4f} | {ht['recall_at_10']:.4f} | {hx['empty_queries']} | {ht['empty_queries']} |")
        lines.append(f"| **{ds_name}** ({n_docs:,} / {n_q}) | Shared `bge-m3` Vector-Only | {vx['ndcg_at_10']:.4f} | {vt['ndcg_at_10']:.4f} | {vx['recall_at_10']:.4f} | {vt['recall_at_10']:.4f} | {vx['empty_queries']} | {vt['empty_queries']} |")

    lines.extend([
        "",
        "## Latency (p50 / p95 / p99 ms) & Storage / Ingest Footprint",
        "",
        "| Dataset | Arm | Query Embed p50/p95 | XERJ Total p50/p95/p99 (Est Engine p50) | TreeDB Total p50/p95/p99 (Est Engine p50) | XERJ Ingest | TreeDB Ingest | XERJ Disk (WAL-excl / incl) | TreeDB Disk (WAL-excl / incl) |",
        "| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |",
    ])
    for ds_name, ds in rep["datasets"].items():
        eb = ds["query_embed_baseline"]
        for arm_key, xmode, tmode, label in [
            ("lexical", "bm25", "bm25f", "Lexical"),
            ("hybrid", "hybrid", "hybrid", "Hybrid (`bge-m3`)"),
        ]:
            xr = ds[arm_key]["xerj"]
            tr = ds[arm_key]["treedb"]
            xm = xr["modes"][xmode]
            tm = tr["modes"][tmode]
            xl = xm["e2e_latency"]
            tl = tm["e2e_latency"]
            eb_str = "—" if arm_key == "lexical" else f"{eb['p50_ms']} / {eb['p95_ms']} ms"
            lines.append(
                f"| **{ds_name}** | {label} | {eb_str} | "
                f"{xl['p50_ms']} / {xl['p95_ms']} / {xl['p99_ms']} ms ({xm['est_engine_p50_ms']} ms) | "
                f"{tl['p50_ms']} / {tl['p95_ms']} / {tl['p99_ms']} ms ({tm['est_engine_p50_ms']} ms) | "
                f"{xr['ingest_s']} s ({xr['ingest_docs_s']} d/s) | {tr['ingest_s']} s ({tr['ingest_docs_s']} d/s) | "
                f"{mib(xr['disk_wal_excl_bytes'])} / {mib(xr['disk_wal_incl_bytes'])} | "
                f"{mib(tr['disk_wal_excl_bytes'])} / {mib(tr['disk_wal_incl_bytes'])} |"
            )

    lines.extend([
        "",
        "## Memory & Parity Verification",
        "",
        "| Dataset | Arm | Parity (Docs) | XERJ Peak Ingest / Post-Query RSS | TreeDB Peak Ingest / Post-Query RSS | XERJ Embed Texts | TreeDB Embed Texts |",
        "| --- | --- | --- | ---: | ---: | ---: | ---: |",
    ])
    for ds_name, ds in rep["datasets"].items():
        for arm_key, label in [("lexical", "Lexical"), ("hybrid", "Hybrid (`bge-m3`)")]:
            xr = ds[arm_key]["xerj"]
            tr = ds[arm_key]["treedb"]
            x_peak = "N/A" if xr.get("peak_ingest_rss_mb") is None else f"{xr['peak_ingest_rss_mb']}"
            t_peak = "N/A" if tr.get("peak_ingest_rss_mb") is None else f"{tr['peak_ingest_rss_mb']}"
            lines.append(
                f"| **{ds_name}** | {label} | "
                f"XERJ {xr['docs_indexed']:,} / TreeDB {tr['files_indexed']:,} ({tr['chunks_indexed']:,} chunks) | "
                f"{x_peak} / {xr['post_query_rss_mb']} MiB | "
                f"{t_peak} / {tr['post_query_rss_mb']} MiB | "
                f"{xr['embed_texts_delta']:,} | {tr['embed_texts_delta']:,} |"
            )
    lines.append("")
    return "\n".join(lines)


def main() -> None:
    ap = argparse.ArgumentParser()
    ap.add_argument("--xerj-bin", required=True, type=Path)
    ap.add_argument("--treedb-bin", required=True, type=Path)
    ap.add_argument("--beir-dir", required=True, type=Path)
    ap.add_argument("--datasets", default="nfcorpus,scifact,fiqa")
    ap.add_argument("--embed-url", default="http://127.0.0.1:8089/v1")
    ap.add_argument("--embed-model", default="BAAI/bge-m3")
    ap.add_argument("--work-dir", required=True, type=Path)
    ap.add_argument("--out-dir", required=True, type=Path)
    ap.add_argument("--keep-data", action="store_true")
    ap.add_argument("--reuse-xerj-from", type=Path, default=None, help="Optional prior results.json from the same host/XERJ binary to reuse XERJ numbers for datasets in --reuse-xerj-datasets")
    ap.add_argument("--reuse-xerj-datasets", default="", help="Comma-separated dataset names to reuse XERJ results for (requires --reuse-xerj-from)")
    args = ap.parse_args()

    fs_type = check_not_tmpfs(args.work_dir)
    args.out_dir.mkdir(parents=True, exist_ok=True)
    emb_info = get_embed_health(args.embed_url)
    print(f"[node3] shared embedder healthy: {emb_info}", flush=True)

    prior_xerj: dict[str, Any] = {}
    reuse_set = {d.strip() for d in args.reuse_xerj_datasets.split(",") if d.strip()}
    if args.reuse_xerj_from is not None and reuse_set:
        prior_data = json.loads(args.reuse_xerj_from.read_text(encoding="utf-8"))
        prior_xerj = prior_data.get("datasets", {})

    datasets_rep: dict[str, Any] = {}
    base_port = 19510
    for idx, ds_name in enumerate([d.strip() for d in args.datasets.split(",") if d.strip()]):
        ds_dir = args.beir_dir / ds_name
        docs, queries, qrels = load_beir_dataset(ds_dir)
        md_dir = args.work_dir / f"md-{ds_name}"
        rel_to_doc_id, corpus_bytes, empty_docs = materialize_markdown_corpus(docs, md_dir)
        print(f"[node3] === {ds_name}: docs={len(docs):,} (empty={empty_docs}), test_queries={len(qrels)}, md_bytes={corpus_bytes:,} ===", flush=True)

        emb_base = benchmark_query_embedding_baseline(args.embed_url, args.embed_model, queries, qrels)
        print(f"[node3] {ds_name} standalone query embed latency: p50={emb_base['p50_ms']} ms p95={emb_base['p95_ms']} ms", flush=True)

        p = base_port + idx * 10
        if ds_name in reuse_set and ds_name in prior_xerj:
            print(f"[node3] {ds_name} lexical XERJ reused from {args.reuse_xerj_from} (unchanged xerj v1.0.0-rc.105 on same host)...", flush=True)
            lx = prior_xerj[ds_name]["lexical"]["xerj"]
        else:
            print(f"[node3] {ds_name} lexical XERJ...", flush=True)
            lx = run_xerj_beir(args.xerj_bin, ds_name, "lexical", docs, queries, qrels, corpus_bytes, args.work_dir, p, args.embed_url, args.embed_model, emb_base["p50_ms"])
            print(f"[node3] {ds_name} lexical XERJ done: nDCG@10={lx['modes']['bm25']['ndcg_at_10']} ingest={lx['ingest_s']}s", flush=True)

        print(f"[node3] {ds_name} lexical TreeDB WAL-on...", flush=True)
        lt = run_treedb_beir(args.treedb_bin, ds_name, "lexical", md_dir, rel_to_doc_id, len(docs), empty_docs, queries, qrels, corpus_bytes, args.work_dir, p + 1, args.embed_url, args.embed_model, emb_base["p50_ms"])
        print(f"[node3] {ds_name} lexical TreeDB done: nDCG@10={lt['modes']['bm25f']['ndcg_at_10']} ingest={lt['ingest_s']}s", flush=True)

        if ds_name in reuse_set and ds_name in prior_xerj:
            print(f"[node3] {ds_name} hybrid XERJ reused from {args.reuse_xerj_from} (unchanged xerj v1.0.0-rc.105 on same host)...", flush=True)
            hx = prior_xerj[ds_name]["hybrid"]["xerj"]
        else:
            print(f"[node3] {ds_name} hybrid XERJ (shared bge-m3)...", flush=True)
            hx = run_xerj_beir(args.xerj_bin, ds_name, "hybrid", docs, queries, qrels, corpus_bytes, args.work_dir, p + 2, args.embed_url, args.embed_model, emb_base["p50_ms"])
            print(f"[node3] {ds_name} hybrid XERJ done: hybrid nDCG@10={hx['modes']['hybrid']['ndcg_at_10']} vec={hx['modes']['vector']['ndcg_at_10']} ingest={hx['ingest_s']}s", flush=True)

        print(f"[node3] {ds_name} hybrid TreeDB WAL-on (shared bge-m3)...", flush=True)
        ht = run_treedb_beir(args.treedb_bin, ds_name, "hybrid", md_dir, rel_to_doc_id, len(docs), empty_docs, queries, qrels, corpus_bytes, args.work_dir, p + 3, args.embed_url, args.embed_model, emb_base["p50_ms"])
        print(f"[node3] {ds_name} hybrid TreeDB done: hybrid nDCG@10={ht['modes']['hybrid']['ndcg_at_10']} vec={ht['modes']['vector']['ndcg_at_10']} ingest={ht['ingest_s']}s", flush=True)

        datasets_rep[ds_name] = {
            "docs": len(docs),
            "empty_source_docs": empty_docs,
            "test_queries": len(qrels),
            "md_corpus_bytes": corpus_bytes,
            "query_embed_baseline": emb_base,
            "lexical": {"xerj": lx, "treedb": lt},
            "hybrid": {"xerj": hx, "treedb": ht},
        }
        # Checkpoint partial results in work_dir so long FiQA runs never lose prior datasets or dirty out_dir.
        (args.work_dir / f"partial_{ds_name}.json").write_text(json.dumps(datasets_rep[ds_name], indent=2) + "\n", encoding="utf-8")

        if not args.keep_data:
            for d in args.work_dir.glob(f"*{ds_name}*"):
                if d.is_dir():
                    shutil.rmtree(d, ignore_errors=True)

    rep = {
        "benchmark": "beir-public-retrieval-shared-bge-m3",
        "timestamp_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "host": {
            "hostname": platform.node(),
            "machine": platform.machine(),
            "cpus": os.cpu_count(),
            "fs_type": fs_type,
        },
        "embedder": {
            "endpoint": args.embed_url,
            "model": emb_info.get("model", args.embed_model),
            "dims": emb_info.get("dims", 1024),
            "max_length": emb_info.get("max_length", 8192),
            "device": emb_info.get("device", "cuda"),
        },
        "datasets": datasets_rep,
    }
    (args.out_dir / "results.json").write_text(json.dumps(rep, indent=2) + "\n", encoding="utf-8")
    md = format_markdown(rep)
    (args.out_dir / "README.md").write_text(md + "\n", encoding="utf-8")
    print("\n" + md, flush=True)


if __name__ == "__main__":
    main()
