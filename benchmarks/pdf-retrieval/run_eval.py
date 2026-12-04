#!/usr/bin/env python3
"""
Reproducible 35-query PDF Retrieval Evaluation & Ablation Harness for treedb-repo-mcp.

Drives the compiled `treedb-repo-mcp` binary end-to-end (`sync` + `mcp --readonly`
JSON-RPC `search_code`) over 5 real open-access arXiv PDFs (`corpus.json`, 130 pages)
using real LiteParse (`lit crates-v2.21.5`) and real EmbeddingGemma 2 (`embeddinggemma-2`).

Measures:
  - MRR@10, Recall@1, Recall@5, Recall@10, nDCG@10 (overall & per-category)
  - Chunk count, sync+embed wall-time, WAL-excluded durable TreeDB disk bytes
  - References pollution in top-5 for non-reference queries

Ablation suites:
  1. chunk_size: 1200/180 vs 1500/220 vs 2200/250 vs 3000/300 runes (Lexical / Vector / Hybrid)
  2. query_prefix: "task: code retrieval | query: " vs "task: search result | query: "
  3. embed_text: raw body vs contextual header (Title | Section | Pages) + HTML table flattening
  4. ranking modes: Lexical BM25F vs Vector-only vs Hybrid RRF (with top-5 is_references pollution counts)
"""

import argparse
import hashlib
import json
import math
import os
import platform
import shutil
import socket
import statistics
import subprocess
import sys
import tempfile
import time
import urllib.request
from pathlib import Path


SCRIPT_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPT_DIR.parent.parent


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for block in iter(lambda: f.read(1 << 20), b""):
            h.update(block)
    return h.hexdigest()


def ensure_corpus(corpus_manifest: dict, corpus_dir: Path) -> None:
    corpus_dir.mkdir(parents=True, exist_ok=True)
    for doc in corpus_manifest["documents"]:
        dest = corpus_dir / doc["filename"]
        expected = (doc.get("sha256") or "").strip().lower()
        if dest.exists() and dest.stat().st_size > 1000:
            got = sha256_file(dest).lower()
            if expected and got != expected:
                raise RuntimeError(
                    f"cached corpus file {dest} sha256 mismatch: got {got}, expected {expected}"
                )
            continue
        print(f"[corpus] downloading {doc['filename']} from {doc['url']} ...", file=sys.stderr)
        req = urllib.request.Request(doc["url"], headers={"User-Agent": "treedb-repo-mcp-eval/1.0"})
        with urllib.request.urlopen(req, timeout=120) as resp, dest.open("wb") as out:
            shutil.copyfileobj(resp, out)
        got = sha256_file(dest).lower()
        if expected and got != expected:
            dest.unlink(missing_ok=True)
            raise RuntimeError(
                f"downloaded corpus file {dest.name} sha256 mismatch: got {got}, expected {expected}"
            )


def dir_size_bytes(root: Path, exclude_dirs=()) -> int:
    total = 0
    if not root.exists():
        return 0
    excl = set(exclude_dirs)
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = [d for d in dirnames if d not in excl]
        for fn in filenames:
            p = Path(dirpath) / fn
            try:
                total += p.stat().st_size
            except OSError:
                pass
    return total


def pick_free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def find_cached_llama_assets():
    home = Path.home()
    base = home / ".cache" / "treedb-embed-models"
    gguf = base / "gguf" / "embeddinggemma-2-UD-Q4_K_XL.gguf"
    if not gguf.exists():
        return None, None
    llama_bin = None
    for cand in sorted(base.glob("llama-*/llama-server"), reverse=True):
        if cand.is_file() and os.access(cand, os.X_OK):
            llama_bin = cand
            break
    return llama_bin, gguf


def embed_texts_http(base_url: str, model_name: str, texts: list, batch_size: int = 16):
    vecs = []
    url = f"{base_url.rstrip('/')}/embeddings"
    for i in range(0, len(texts), batch_size):
        batch = texts[i : i + batch_size]
        payload = json.dumps({"model": model_name, "input": batch}).encode("utf-8")
        req = urllib.request.Request(
            url,
            data=payload,
            headers={"Content-Type": "application/json"},
            method="POST",
        )
        with urllib.request.urlopen(req, timeout=120) as resp:
            data = json.loads(resp.read().decode("utf-8"))
        items = sorted(data["data"], key=lambda x: x["index"])
        for item in items:
            v = item["embedding"]
            norm = math.sqrt(sum(x * x for x in v)) or 1.0
            vecs.append([x / norm for x in v])
    return vecs


class LocalLlamaServer:
    """Manages one shared llama-server --embedding instance across ablations."""

    def __init__(self, binary_path: Path, gguf_path: Path):
        self.binary_path = binary_path
        self.gguf_path = gguf_path
        self.port = pick_free_port()
        self.base_url = f"http://127.0.0.1:{self.port}/v1"
        self.proc = None

    def start(self):
        cmd = [
            str(self.binary_path),
            "--model",
            str(self.gguf_path),
            "--embedding",
            "--pooling",
            "mean",
            "--ctx-size",
            "8192",
            "--ubatch-size",
            "2048",
            "--batch-size",
            "2048",
            "--host",
            "127.0.0.1",
            "--port",
            str(self.port),
            "--log-disable",
        ]
        self.proc = subprocess.Popen(
            cmd,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        deadline = time.time() + 45
        health_url = f"http://127.0.0.1:{self.port}/health"
        while time.time() < deadline:
            if self.proc.poll() is not None:
                raise RuntimeError(f"llama-server exited early with code {self.proc.returncode}")
            try:
                with urllib.request.urlopen(health_url, timeout=2) as r:
                    if r.status == 200:
                        return
            except Exception:
                time.sleep(0.25)
        self.stop()
        raise RuntimeError("timed out waiting for llama-server /health")

    def embed_texts(self, texts, batch_size=16):
        return embed_texts_http(self.base_url, self.gguf_path.name, texts, batch_size=batch_size)

    def stop(self):
        if self.proc is not None and self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait(timeout=5)
        self.proc = None


class MCPStdioClient:
    """Drives `treedb-repo-mcp mcp --readonly` over newline-delimited stdio JSON-RPC."""

    def __init__(self, cmd):
        self.cmd = cmd
        self.proc = None
        self._next_id = 1

    def __enter__(self):
        self.proc = subprocess.Popen(
            self.cmd,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            bufsize=1,
        )
        self._rpc(
            "initialize",
            {
                "protocolVersion": "2024-11-05",
                "capabilities": {},
                "clientInfo": {"name": "pdf-eval", "version": "1.0"},
            },
        )
        self._notify("notifications/initialized", {})
        return self

    def __exit__(self, exc_type, exc, tb):
        if self.proc is not None:
            try:
                if self.proc.stdin:
                    self.proc.stdin.close()
                self.proc.wait(timeout=10)
            except Exception:
                self.proc.kill()
        self.proc = None

    def _notify(self, method, params):
        msg = json.dumps({"jsonrpc": "2.0", "method": method, "params": params})
        self.proc.stdin.write(msg + "\n")
        self.proc.stdin.flush()

    def _rpc(self, method, params):
        req_id = self._next_id
        self._next_id += 1
        msg = json.dumps({"jsonrpc": "2.0", "id": req_id, "method": method, "params": params})
        self.proc.stdin.write(msg + "\n")
        self.proc.stdin.flush()
        while True:
            line = self.proc.stdout.readline()
            if not line:
                err_out = self.proc.stderr.read() if self.proc.stderr else ""
                raise RuntimeError(f"MCP process EOF during {method}; stderr={err_out[:500]}")
            line = line.strip()
            if not line:
                continue
            resp = json.loads(line)
            if resp.get("id") == req_id:
                if "error" in resp and resp["error"] is not None:
                    raise RuntimeError(f"MCP error in {method}: {resp['error']}")
                return resp["result"]

    def search_code(self, query: str, mode: str, top_k: int = 10, max_chunks_per_file: int = 2):
        res = self._rpc(
            "tools/call",
            {
                "name": "search_code",
                "arguments": {
                    "query": query,
                    "mode": mode,
                    "top_k": top_k,
                    "max_chunks_per_file": max_chunks_per_file,
                    "response_mode": "compact",
                },
            },
        )
        if res.get("isError"):
            raise RuntimeError(f"search_code error: {res}")
        content = res.get("content") or []
        txt = content[0]["text"] if content else "{}"
        return json.loads(txt)


def hit_matched_pages(hit: dict, gold_pdf: str, gold_pages: set) -> set:
    if hit.get("path") != gold_pdf:
        return set()
    sp = int(hit.get("start_page") or 0)
    ep = int(hit.get("end_page") or sp)
    if ep < sp:
        ep = sp
    if sp <= 0:
        return set()
    return {p for p in gold_pages if sp <= p <= ep}


def evaluate_hits(per_query_hits, queries, max_chunks_per_file=2):
    mrr10, r1, r5, r10, ndcg10 = [], [], [], [], []
    ref_in_top5 = 0
    by_cat = {}
    details = []

    for hits, q in zip(per_query_hits, queries):
        gold_pdf = q["pdf"]
        gold_pages = set(q["pages"])
        top10 = hits[:10]

        first_rel_rank = None
        for rank, h in enumerate(top10, 1):
            if hit_matched_pages(h, gold_pdf, gold_pages):
                first_rel_rank = rank
                break

        rr = (1.0 / first_rel_rank) if first_rel_rank is not None else 0.0
        hit1 = 1.0 if first_rel_rank == 1 else 0.0
        hit5 = 1.0 if (first_rel_rank is not None and first_rel_rank <= 5) else 0.0
        hit10 = 1.0 if first_rel_rank is not None else 0.0

        # Deduplicated gold-page nDCG@10 strictly bounded in [0, 1].
        # Each newly covered gold page earns 1/log2(rank+1) and all matched pages
        # are recorded as seen so redundant overlapping hits earn zero extra gain.
        seen_pages = set()
        dcg = 0.0
        for rank, h in enumerate(top10, 1):
            mp = hit_matched_pages(h, gold_pdf, gold_pages)
            new_p = mp - seen_pages
            if new_p:
                dcg += len(new_p) / math.log2(rank + 1)
                seen_pages.update(new_p)
        idcg = float(len(gold_pages))
        ndcg = (dcg / idcg) if idcg > 0 else 0.0

        refs_top5 = sum(1 for h in hits[:5] if h.get("is_references"))
        ref_in_top5 += refs_top5

        mrr10.append(rr)
        r1.append(hit1)
        r5.append(hit5)
        r10.append(hit10)
        ndcg10.append(ndcg)

        cat = q["category"]
        by_cat.setdefault(cat, []).append((rr, hit1, hit5, hit10, ndcg, refs_top5))

        top3_summary = [
            {
                "rank": i + 1,
                "path": h.get("path"),
                "pages": [h.get("start_page"), h.get("end_page")],
                "score": round(float(h.get("score") or 0.0), 5),
                "is_references": bool(h.get("is_references")),
            }
            for i, h in enumerate(hits[:3])
        ]
        details.append(
            {
                "id": q["id"],
                "category": cat,
                "rr": round(rr, 4),
                "first_rel_rank": first_rel_rank,
                "refs_in_top5": refs_top5,
                "top3": top3_summary,
            }
        )

    cat_metrics = {}
    for cat, rows in sorted(by_cat.items()):
        cat_metrics[cat] = {
            "count": len(rows),
            "mrr_at_10": round(statistics.mean(r[0] for r in rows), 4),
            "recall_at_1": round(statistics.mean(r[1] for r in rows), 4),
            "recall_at_5": round(statistics.mean(r[2] for r in rows), 4),
            "recall_at_10": round(statistics.mean(r[3] for r in rows), 4),
            "ndcg_at_10": round(statistics.mean(r[4] for r in rows), 4),
            "ref_hits_in_top5": sum(r[5] for r in rows),
        }

    return {
        "mrr_at_10": round(statistics.mean(mrr10), 4),
        "recall_at_1": round(statistics.mean(r1), 4),
        "recall_at_5": round(statistics.mean(r5), 4),
        "recall_at_10": round(statistics.mean(r10), 4),
        "ndcg_at_10": round(statistics.mean(ndcg10), 4),
        "ref_hits_in_top5": ref_in_top5,
        "by_category": cat_metrics,
        "details": details,
    }


def run_sync(
    binary: Path,
    corpus_dir: Path,
    data_dir: Path,
    chunk_size: int,
    chunk_overlap: int,
    embed_url: str,
    query_prefix: str,
    embed_managed: bool = False,
    clean: bool = True,
):
    if clean and data_dir.exists():
        shutil.rmtree(data_dir)
    cmd = [
        str(binary),
        "sync",
        "--repo",
        str(corpus_dir),
        "--data-dir",
        str(data_dir),
        "--no-github",
        "--pdf-ocr=off",
        "--pdf-chunk-size",
        str(chunk_size),
        "--pdf-chunk-overlap",
        str(chunk_overlap),
        "--embed-preset",
        "embeddinggemma-2",
    ]
    if embed_managed:
        cmd.append("--embed-managed")
    elif embed_url:
        cmd.extend(["--embed-url", embed_url])
    if query_prefix is not None:
        cmd.extend(["--embed-query-prefix", query_prefix])

    t0 = time.perf_counter()
    proc = subprocess.run(cmd, capture_output=True, text=True, check=False)
    wall_s = time.perf_counter() - t0
    if proc.returncode != 0:
        raise RuntimeError(f"sync failed (rc={proc.returncode}):\nSTDOUT:\n{proc.stdout}\nSTDERR:\n{proc.stderr}")

    # stdout is JSON status report
    status = json.loads(proc.stdout)
    treedb_dir = data_dir / "treedb"
    disk_total = dir_size_bytes(treedb_dir)
    disk_wal_excl = dir_size_bytes(treedb_dir, exclude_dirs=("wal",))
    chunks = int(status.get("repo_sync_state", {}).get("chunks_indexed") or 0)
    return {
        "chunks": chunks,
        "sync_wall_sec": round(wall_s, 3),
        "disk_bytes_wal_excluded": disk_wal_excl,
        "disk_bytes_total": disk_total,
        "status": status,
    }


def eval_modes_via_mcp(
    binary: Path,
    corpus_dir: Path,
    data_dir: Path,
    queries: list,
    modes: list,
    embed_url: str,
    query_prefix: str,
    embed_managed: bool = False,
    top_k: int = 10,
    max_chunks_per_file: int = 2,
):
    cmd = [
        str(binary),
        "mcp",
        "--readonly",
        "--repo",
        str(corpus_dir),
        "--data-dir",
        str(data_dir),
        "--no-github",
        "--embed-preset",
        "embeddinggemma-2",
    ]
    if embed_managed:
        cmd.append("--embed-managed")
    elif embed_url:
        cmd.extend(["--embed-url", embed_url])
    if query_prefix is not None:
        cmd.extend(["--embed-query-prefix", query_prefix])

    out = {}
    with MCPStdioClient(cmd) as client:
        for mode in modes:
            per_q_hits = []
            latencies_ms = []
            for q in queries:
                t0 = time.perf_counter()
                resp = client.search_code(
                    q["query"],
                    mode=mode,
                    top_k=top_k,
                    max_chunks_per_file=max_chunks_per_file,
                )
                latencies_ms.append((time.perf_counter() - t0) * 1000.0)
                per_q_hits.append(resp.get("hits") or [])
            metrics = evaluate_hits(per_q_hits, queries, max_chunks_per_file=max_chunks_per_file)
            metrics["query_p50_ms"] = round(statistics.median(latencies_ms), 2)
            out[mode] = metrics
    return out


def export_chunks(binary: Path, data_dir: Path, out_jsonl: Path) -> list:
    cmd = [
        str(binary),
        "db",
        "export-jsonl",
        "--db",
        str(data_dir),
        "--collections",
        "repo_chunks",
        "--out",
        str(out_jsonl),
    ]
    proc = subprocess.run(cmd, capture_output=True, text=True, check=False)
    if proc.returncode != 0:
        raise RuntimeError(f"export-jsonl failed: {proc.stderr}")
    chunks = []
    with out_jsonl.open("r", encoding="utf-8") as f:
        for line in f:
            rec = json.loads(line)
            if rec.get("type") == "doc" and rec.get("collection") == "repo_chunks":
                chunks.append(rec["doc"])
    chunks.sort(key=lambda d: (d.get("path", ""), int(d.get("chunk_ordinal") or 0)))
    return chunks


def format_contextual_header(doc: dict) -> str:
    meta = doc.get("meta") or {}
    parts = []
    title = (doc.get("title") or meta.get("doc_title") or "").strip()
    if title:
        parts.append(title)
    author = (meta.get("author") or "").strip()
    if author:
        parts.append(author)
    heading = (doc.get("heading") or "").strip()
    if heading:
        parts.append(heading)
    sp = int(meta.get("start_page") or 0)
    ep = int(meta.get("end_page") or sp)
    if sp > 0:
        if ep > sp:
            parts.append(f"Pages p{sp}-p{ep}")
        else:
            parts.append(f"Pages p{sp}")
    body = (doc.get("body") or "").strip()
    if not parts:
        return body
    return " | ".join(parts) + "\n\n" + body


def run_embed_text_ablation(
    embed_fn,
    chunks: list,
    queries: list,
    query_prefix: str,
    max_chunks_per_file: int = 2,
):
    """Compares raw chunk body vs contextual header (Title | Section | Pages) embeddings
    on the exact exported PDF chunks + LightOnOCR-style HTML table flattening check."""
    q_texts = [query_prefix + q["query"] for q in queries]
    q_vecs = embed_fn(q_texts, batch_size=16)

    def eval_corpus_texts(texts):
        t0 = time.perf_counter()
        c_vecs = embed_fn(texts, batch_size=16)
        embed_s = time.perf_counter() - t0
        per_q_hits = []
        for qv in q_vecs:
            scored = []
            for idx, cv in enumerate(c_vecs):
                score = sum(a * b for a, b in zip(qv, cv))
                scored.append((score, idx))
            scored.sort(key=lambda x: -x[0])
            # Apply max_chunks_per_file=2 parent cap matching search_code
            counts = {}
            hits = []
            for score, idx in scored:
                doc = chunks[idx]
                p = doc.get("path", "")
                if counts.get(p, 0) >= max_chunks_per_file:
                    continue
                counts[p] = counts.get(p, 0) + 1
                meta = doc.get("meta") or {}
                hits.append(
                    {
                        "path": p,
                        "start_page": meta.get("start_page", 0),
                        "end_page": meta.get("end_page", 0),
                        "score": score,
                        "is_references": bool(meta.get("is_references", False)),
                    }
                )
                if len(hits) >= 10:
                    break
            per_q_hits.append(hits)
        res = evaluate_hits(per_q_hits, queries, max_chunks_per_file=max_chunks_per_file)
        res["embed_wall_sec"] = round(embed_s, 3)
        return res

    raw_texts = [(d.get("body") or "").strip() for d in chunks]
    ctx_texts = [format_contextual_header(d) for d in chunks]

    raw_res = eval_corpus_texts(raw_texts)
    ctx_res = eval_corpus_texts(ctx_texts)

    # Also measure HTML table flattening cosine similarity delta on LightOnOCR-style HTML tables
    # built directly from Attention Table 2 and DeepSeekMath Table 5 numerical results.
    html_table_pairs = [
        (
            "Table 2 WMT 2014 English-to-German 28.4 BLEU and English-to-French 41.8 BLEU Transformer big",
            "<table><thead><tr><th>Model</th><th>EN-DE BLEU</th><th>EN-FR BLEU</th><th>EN-DE FLOPs</th></tr></thead>"
            "<tbody><tr><td>ConvS2S Ensemble</td><td>26.36</td><td>41.29</td><td>7.7e19</td></tr>"
            "<tr><td>Transformer (base model)</td><td>27.3</td><td>38.1</td><td>3.3e18</td></tr>"
            "<tr><td>Transformer (big)</td><td>28.4</td><td>41.8</td><td>2.3e19</td></tr></tbody></table>",
            "Attention Is All You Need | 6.1 Machine Translation | Pages p8\n\n"
            "Model | EN-DE BLEU | EN-FR BLEU | EN-DE FLOPs\n"
            "ConvS2S Ensemble | 26.36 | 41.29 | 7.7e19\n"
            "Transformer (base model) | 27.3 | 38.1 | 3.3e18\n"
            "Transformer (big) | 28.4 | 41.8 | 2.3e19",
        ),
        (
            "Table 5 DeepSeekMath-RL 7B Chain-of-Thought 88.2% GSM8K 51.7% MATH and Tool-Integrated Reasoning",
            "<table><thead><tr><th>Model</th><th>Size</th><th>GSM8K</th><th>MATH</th><th>CMATH</th></tr></thead>"
            "<tbody><tr><td>WizardMath-v1.0</td><td>70B</td><td>81.6%</td><td>22.7%</td><td>64.8%</td></tr>"
            "<tr><td>DeepSeekMath-Instruct</td><td>7B</td><td>82.9%</td><td>46.8%</td><td>73.2%</td></tr>"
            "<tr><td>DeepSeekMath-RL</td><td>7B</td><td>88.2%</td><td>51.7%</td><td>79.6%</td></tr></tbody></table>",
            "DeepSeekMath: Pushing the Limits of Mathematical Reasoning in Open Language Models | 4.2 Training and Evaluating DeepSeekMath-RL | Pages p12\n\n"
            "Model | Size | GSM8K | MATH | CMATH\n"
            "WizardMath-v1.0 | 70B | 81.6% | 22.7% | 64.8%\n"
            "DeepSeekMath-Instruct | 7B | 82.9% | 46.8% | 73.2%\n"
            "DeepSeekMath-RL | 7B | 88.2% | 51.7% | 79.6%",
        ),
    ]
    tbl_deltas = []
    for q_str, raw_html, flat_ctx in html_table_pairs:
        vecs = embed_fn([query_prefix + q_str, raw_html, flat_ctx], batch_size=4)
        sim_raw = sum(a * b for a, b in zip(vecs[0], vecs[1]))
        sim_flat = sum(a * b for a, b in zip(vecs[0], vecs[2]))
        tbl_deltas.append(
            {
                "query": q_str[:72],
                "raw_html_chars": len(raw_html),
                "flat_ctx_chars": len(flat_ctx),
                "cosine_raw_html": round(sim_raw, 4),
                "cosine_flat_contextual": round(sim_flat, 4),
                "delta": round(sim_flat - sim_raw, 4),
            }
        )

    return {
        "raw_body_vector": {k: v for k, v in raw_res.items() if k != "details"},
        "contextual_header_vector": {k: v for k, v in ctx_res.items() if k != "details"},
        "html_table_flattening_probe": tbl_deltas,
    }


def strip_details(d: dict) -> dict:
    return {k: v for k, v in d.items() if k != "details"}


def main():
    ap = argparse.ArgumentParser(description="PDF retrieval evaluation & ablation harness")
    ap.add_argument("--binary", type=Path, required=True, help="Path to compiled treedb-repo-mcp binary")
    ap.add_argument("--corpus-dir", type=Path, required=True, help="Directory to store/read the 5 arXiv PDFs")
    ap.add_argument("--work-dir", type=Path, default=None, help="Temp directory for ephemeral TreeDB indexes")
    ap.add_argument("--out-json", type=Path, default=None, help="Path to write JSON results")
    ap.add_argument("--keep-dbs", action="store_true", help="Do not delete temporary DB dirs after run")
    ap.add_argument(
        "--suite",
        choices=["all", "default", "chunk_size", "prefix", "embed_text"],
        default="all",
        help="Which ablation suite to run",
    )
    ap.add_argument("--default-chunk-size", type=int, default=1500)
    ap.add_argument("--default-chunk-overlap", type=int, default=220)
    ap.add_argument("--embed-url", type=str, default="", help="Optional existing OpenAI-compatible /v1 embedding URL")
    ap.add_argument("--show-misses", action="store_true", help="Print per-query misses to stderr")
    args = ap.parse_args()
    args.binary = args.binary.resolve()

    corpus_manifest = json.loads((SCRIPT_DIR / "corpus.json").read_text(encoding="utf-8"))
    queries_data = json.loads((SCRIPT_DIR / "queries.json").read_text(encoding="utf-8"))
    queries = queries_data["queries"]

    ensure_corpus(corpus_manifest, args.corpus_dir)

    work_dir = args.work_dir or Path(tempfile.mkdtemp(prefix="treedb_pdf_eval_"))
    work_dir.mkdir(parents=True, exist_ok=True)
    created_work_dir = args.work_dir is None
    created_db_dirs = set()
    synced_in_run = set()

    llama = None
    embed_url = args.embed_url.strip()
    embed_managed = False

    git_sha = ""
    try:
        git_sha = subprocess.check_output(
            ["git", "-C", str(REPO_ROOT), "rev-parse", "--short", "HEAD"], text=True
        ).strip()
    except Exception:
        pass

    results = {
        "git_sha": git_sha,
        "timestamp_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "host": {
            "platform": platform.platform(),
            "machine": platform.machine(),
            "python": platform.python_version(),
        },
        "corpus_docs": len(corpus_manifest["documents"]),
        "query_count": len(queries),
        "ablations": {},
    }

    corpus_prefix = "task: search result | query: "
    code_prefix = "task: code retrieval | query: "

    try:
        if embed_url:
            print(f"[embed] using external embedding server at {embed_url}", file=sys.stderr)
        else:
            # Warm up / locate cached llama-server so one shared Metal process serves all ablations cleanly.
            llama_bin, gguf_path = find_cached_llama_assets()
            if llama_bin is None or gguf_path is None:
                print("[setup] running embed-warmup --preset embeddinggemma-2 ...", file=sys.stderr)
                subprocess.run([str(args.binary), "embed-warmup", "--preset", "embeddinggemma-2"], check=True)
                llama_bin, gguf_path = find_cached_llama_assets()
            if llama_bin and gguf_path:
                llama = LocalLlamaServer(llama_bin, gguf_path)
                llama.start()
                embed_url = llama.base_url
                print(f"[embed] shared llama-server ready at {embed_url}", file=sys.stderr)
            else:
                embed_managed = True

        # 1. Chunk size & overlap ablation
        if args.suite in ("all", "chunk_size"):
            chunk_configs = [
                (1200, 180),
                (1500, 220),
                (2200, 250),
                (3000, 300),
            ]
            cs_results = []
            for sz, ov in chunk_configs:
                label = f"{sz}/{ov}"
                db_dir = work_dir / f"db_chunk_{sz}_{ov}"
                if not db_dir.exists():
                    created_db_dirs.add(db_dir)
                print(f"[ablation:chunk_size] syncing {label} ...", file=sys.stderr)
                sync_info = run_sync(
                    args.binary,
                    args.corpus_dir,
                    db_dir,
                    chunk_size=sz,
                    chunk_overlap=ov,
                    embed_url=embed_url,
                    query_prefix=corpus_prefix,
                    embed_managed=embed_managed,
                    clean=True,
                )
                synced_in_run.add(db_dir)
                mode_metrics = eval_modes_via_mcp(
                    args.binary,
                    args.corpus_dir,
                    db_dir,
                    queries,
                    modes=["lexical", "vector", "hybrid"],
                    embed_url=embed_url,
                    query_prefix=corpus_prefix,
                    embed_managed=embed_managed,
                )
                entry = {
                    "chunk_size": sz,
                    "chunk_overlap": ov,
                    "chunks": sync_info["chunks"],
                    "sync_wall_sec": sync_info["sync_wall_sec"],
                    "disk_bytes_wal_excluded": sync_info["disk_bytes_wal_excluded"],
                    "disk_bytes_total": sync_info["disk_bytes_total"],
                    "lexical": strip_details(mode_metrics["lexical"]),
                    "vector": strip_details(mode_metrics["vector"]),
                    "hybrid": strip_details(mode_metrics["hybrid"]),
                }
                cs_results.append(entry)
                print(
                    f"  -> {label}: chunks={sync_info['chunks']} wall={sync_info['sync_wall_sec']}s "
                    f"disk={sync_info['disk_bytes_wal_excluded']/1e6:.2f}MB "
                    f"lex_mrr={entry['lexical']['mrr_at_10']:.4f} "
                    f"vec_mrr={entry['vector']['mrr_at_10']:.4f} "
                    f"hyb_mrr={entry['hybrid']['mrr_at_10']:.4f} "
                    f"hyb_r5={entry['hybrid']['recall_at_5']:.4f} "
                    f"hyb_ndcg={entry['hybrid']['ndcg_at_10']:.4f}",
                    file=sys.stderr,
                )
                if args.show_misses and sz == args.default_chunk_size:
                    for det in mode_metrics["hybrid"]["details"]:
                        if det["rr"] < 1.0:
                            print(f"    [miss/subopt] {det['id']} ({det['category']}) rr={det['rr']} top3={det['top3']}", file=sys.stderr)
                if not args.keep_dbs and sz != args.default_chunk_size and db_dir in created_db_dirs:
                    shutil.rmtree(db_dir, ignore_errors=True)
                    created_db_dirs.discard(db_dir)
            results["ablations"]["chunk_size"] = cs_results

        # Ensure default DB is freshly synced (incremental when retained from an earlier run
        # so treedb-repo-mcp checks ChunkConfigFingerprint and rebuilds automatically if stale).
        default_db = work_dir / f"db_chunk_{args.default_chunk_size}_{args.default_chunk_overlap}"
        if default_db not in synced_in_run:
            if not default_db.exists():
                created_db_dirs.add(default_db)
            sync_info = run_sync(
                args.binary,
                args.corpus_dir,
                default_db,
                chunk_size=args.default_chunk_size,
                chunk_overlap=args.default_chunk_overlap,
                embed_url=embed_url,
                query_prefix=corpus_prefix,
                embed_managed=embed_managed,
                clean=False,
            )
            synced_in_run.add(default_db)
        else:
            sync_info = None

        if args.suite == "default":
            mode_metrics = eval_modes_via_mcp(
                args.binary,
                args.corpus_dir,
                default_db,
                queries,
                modes=["lexical", "vector", "hybrid"],
                embed_url=embed_url,
                query_prefix=corpus_prefix,
                embed_managed=embed_managed,
            )
            results["ablations"]["default"] = {
                "chunk_size": args.default_chunk_size,
                "chunk_overlap": args.default_chunk_overlap,
                "sync": sync_info,
                "lexical": strip_details(mode_metrics["lexical"]),
                "vector": strip_details(mode_metrics["vector"]),
                "hybrid": strip_details(mode_metrics["hybrid"]),
            }
            if args.show_misses:
                for m in ("lexical", "vector", "hybrid"):
                    print(f"--- {m} misses / suboptimal ---", file=sys.stderr)
                    for det in mode_metrics[m]["details"]:
                        if det["rr"] < 1.0:
                            print(f"  {det['id']} ({det['category']}) rr={det['rr']} refs5={det['refs_in_top5']} top3={det['top3']}", file=sys.stderr)

        # 2. QueryPrefix ablation
        if args.suite in ("all", "prefix"):
            print("[ablation:query_prefix] running code vs search-result prefix ...", file=sys.stderr)
            prefix_runs = []
            for pname, pval, db_p in [
                ("code_retrieval", code_prefix, work_dir / "db_prefix_code"),
                ("search_result", corpus_prefix, default_db),
            ]:
                if db_p not in synced_in_run:
                    if not db_p.exists():
                        created_db_dirs.add(db_p)
                    run_sync(
                        args.binary,
                        args.corpus_dir,
                        db_p,
                        chunk_size=args.default_chunk_size,
                        chunk_overlap=args.default_chunk_overlap,
                        embed_url=embed_url,
                        query_prefix=pval,
                        embed_managed=embed_managed,
                        clean=False,
                    )
                    synced_in_run.add(db_p)
                mm = eval_modes_via_mcp(
                    args.binary,
                    args.corpus_dir,
                    db_p,
                    queries,
                    modes=["vector", "hybrid"],
                    embed_url=embed_url,
                    query_prefix=pval,
                    embed_managed=embed_managed,
                )
                entry = {
                    "name": pname,
                    "query_prefix": pval,
                    "vector": strip_details(mm["vector"]),
                    "hybrid": strip_details(mm["hybrid"]),
                }
                prefix_runs.append(entry)
                print(
                    f"  -> {pname}: vec_mrr={entry['vector']['mrr_at_10']:.4f} "
                    f"vec_r5={entry['vector']['recall_at_5']:.4f} "
                    f"hyb_mrr={entry['hybrid']['mrr_at_10']:.4f} "
                    f"hyb_r5={entry['hybrid']['recall_at_5']:.4f}",
                    file=sys.stderr,
                )
                if not args.keep_dbs and db_p != default_db and db_p in created_db_dirs:
                    shutil.rmtree(db_p, ignore_errors=True)
                    created_db_dirs.discard(db_p)
            results["ablations"]["query_prefix"] = prefix_runs

        # 3. embedText ablation (raw body vs contextual header + HTML table flattening)
        if args.suite in ("all", "embed_text") and (llama is not None or embed_url):
            print("[ablation:embed_text] running raw body vs contextual header + HTML table probe ...", file=sys.stderr)
            jsonl_path = work_dir / "exported_chunks.jsonl"
            chunks = export_chunks(args.binary, default_db, jsonl_path)
            if llama is not None:
                embed_fn = llama.embed_texts
            else:
                embed_fn = lambda texts, batch_size=16: embed_texts_http(
                    embed_url, "embeddinggemma-2-UD-Q4_K_XL.gguf", texts, batch_size=batch_size
                )
            et_res = run_embed_text_ablation(embed_fn, chunks, queries, query_prefix=corpus_prefix)
            results["ablations"]["embed_text"] = et_res
            print(
                f"  -> raw_body vec_mrr={et_res['raw_body_vector']['mrr_at_10']:.4f} "
                f"ctx_header vec_mrr={et_res['contextual_header_vector']['mrr_at_10']:.4f}",
                file=sys.stderr,
            )
            jsonl_path.unlink(missing_ok=True)
    finally:
        if llama is not None:
            llama.stop()
        if not args.keep_dbs:
            if created_work_dir:
                shutil.rmtree(work_dir, ignore_errors=True)
            else:
                for p in created_db_dirs:
                    shutil.rmtree(p, ignore_errors=True)

    output_str = json.dumps(results, indent=2)
    if args.out_json:
        args.out_json.parent.mkdir(parents=True, exist_ok=True)
        args.out_json.write_text(output_str + "\n", encoding="utf-8")
        print(f"[done] wrote {args.out_json}", file=sys.stderr)
    else:
        print(output_str)


if __name__ == "__main__":
    main()
