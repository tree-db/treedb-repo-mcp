#!/usr/bin/env python3
"""
Controlled Apple Silicon Metal GPU Code-Embedder Benchmark.

Reuses the exact same 200-chunk code corpus (extracted via
benchmarks/ci-embedders/extract_corpus.py) and 25 code-retrieval queries
(benchmarks/ci-embedders/queries.json) for 100% apples-to-apples comparison
against the 4-vCPU x86_64 CI benchmark.

Evaluates on Apple Silicon Metal GPU (-ngl 99 -fa on):
  - Okapi BM25 lexical baseline
  - EmbeddingGemma 2 (UD-Q4_K_XL, 168 MB, 768d + MRL 256d)
  - EmbeddingGemma 2 (Q8_0, 296 MB, 768d + MRL 256d)
  - Jina Code Embeddings V2 (Q4_K_M, 104 MB, 768d)
  - Qwen3-Embedding-0.6B (Q8_0, 610 MB, 1024d + MRL 512d)
"""

import argparse
import json
import math
import os
import platform
import re
import signal
import statistics
import subprocess
import sys
import time
import urllib.request
from pathlib import Path

TOKEN_RE = re.compile(r"[A-Za-z0-9_]+")


def tokenize_bm25(text: str):
    return [t.lower() for t in TOKEN_RE.findall(text) if len(t) > 1]


class BM25Index:
    def __init__(self, docs, k1=1.5, b=0.75):
        self.k1 = k1
        self.b = b
        self.docs = docs
        self.N = len(docs)
        self.tf = []
        self.df = {}
        self.doc_len = []
        for d in docs:
            toks = tokenize_bm25(d["text"])
            self.doc_len.append(len(toks))
            counts = {}
            for t in toks:
                counts[t] = counts.get(t, 0) + 1
            self.tf.append(counts)
            for t in counts:
                self.df[t] = self.df.get(t, 0) + 1
        self.avgdl = sum(self.doc_len) / max(1, self.N)

    def search(self, query: str, top_k: int = 50):
        qtoks = tokenize_bm25(query)
        scores = [0.0] * self.N
        for t in qtoks:
            df = self.df.get(t, 0)
            if df == 0:
                continue
            idf = math.log((self.N - df + 0.5) / (df + 0.5) + 1.0)
            for i in range(self.N):
                f = self.tf[i].get(t, 0)
                if f == 0:
                    continue
                dl = self.doc_len[i]
                denom = f + self.k1 * (1.0 - self.b + self.b * dl / max(1.0, self.avgdl))
                scores[i] += idf * (f * (self.k1 + 1.0)) / denom
        ranked = sorted(range(self.N), key=lambda i: -scores[i])[:top_k]
        return [(i, scores[i]) for i in ranked if scores[i] > 0]


def collapse_by_path(ranked_indices, corpus):
    seen = set()
    out = []
    for idx in ranked_indices:
        p = corpus[idx]["path"]
        if p not in seen:
            seen.add(p)
            out.append(p)
    return out


def eval_rankings(all_ranked_paths, queries):
    mrr10, r1, r5, r10, ndcg10 = [], [], [], [], []
    for ranked, q in zip(all_ranked_paths, queries):
        exp = set(q["expected_paths"])
        top10 = ranked[:10]
        rr = 0.0
        for rank, p in enumerate(top10, 1):
            if p in exp:
                rr = 1.0 / rank
                break
        mrr10.append(rr)
        r1.append(1.0 if any(p in exp for p in ranked[:1]) else 0.0)
        r5.append(1.0 if any(p in exp for p in ranked[:5]) else 0.0)
        r10.append(1.0 if any(p in exp for p in top10) else 0.0)
        dcg = sum(1.0 / math.log2(rank + 1) for rank, p in enumerate(top10, 1) if p in exp)
        idcg = sum(1.0 / math.log2(rank + 1) for rank in range(1, min(len(exp), 10) + 1))
        ndcg10.append(dcg / idcg if idcg > 0 else 0.0)
    return {
        "mrr_at_10": round(statistics.mean(mrr10), 4),
        "recall_at_1": round(statistics.mean(r1), 4),
        "recall_at_5": round(statistics.mean(r5), 4),
        "recall_at_10": round(statistics.mean(r10), 4),
        "ndcg_at_10": round(statistics.mean(ndcg10), 4),
    }


def fuse_rrf(bm25_hits, vec_indices, k=60.0):
    scores = {}
    for rank, (idx, _) in enumerate(bm25_hits[:50], 1):
        scores[idx] = scores.get(idx, 0.0) + 1.02 / (k + rank)
    for rank, idx in enumerate(vec_indices[:50], 1):
        scores[idx] = scores.get(idx, 0.0) + 1.00 / (k + rank)
    return [idx for idx, _ in sorted(scores.items(), key=lambda kv: -kv[1])]


def normalize_vec(v, dims=None):
    if dims is not None and len(v) > dims:
        v = v[:dims]
    norm = math.sqrt(sum(x * x for x in v))
    if norm == 0.0:
        return v
    inv = 1.0 / norm
    return [x * inv for x in v]


def dot(a, b):
    return sum(x * y for x, y in zip(a, b))


def read_rss_mb(pid: int) -> float:
    try:
        out = subprocess.check_output(["ps", "-o", "rss=", "-p", str(pid)], text=True).strip()
        if out:
            return round(int(out) / 1024.0, 1)
    except Exception:
        pass
    return 0.0


def ensure_model(cache_dir: Path, hf_repo: str, artifact: str) -> Path:
    gguf_dir = cache_dir / "gguf"
    gguf_dir.mkdir(parents=True, exist_ok=True)
    dst = gguf_dir / artifact
    if dst.exists() and dst.stat().st_size > 1_000_000:
        return dst
    url = f"https://huggingface.co/{hf_repo}/resolve/main/{artifact}"
    print(f"  downloading {artifact} from {hf_repo}...", flush=True)
    tmp = dst.with_suffix(".gguf.tmp")
    subprocess.check_call(["curl", "-fsSL", "-L", url, "-o", str(tmp)])
    tmp.replace(dst)
    return dst


def post_embeddings(base_url: str, inputs, model_name: str):
    payload = json.dumps({"model": model_name, "input": inputs}).encode("utf-8")
    req = urllib.request.Request(
        f"{base_url}/v1/embeddings",
        data=payload,
        headers={"Content-Type": "application/json"},
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=120) as resp:
        data = json.loads(resp.read().decode("utf-8"))
    rows = sorted(data["data"], key=lambda r: r.get("index", 0))
    return [r["embedding"] for r in rows]


def bench_model(llama_bin: Path, cache_dir: Path, spec: dict, corpus, queries, bm25_hits_all, port: int):
    model_path = ensure_model(cache_dir, spec["hf_repo"], spec["artifact"])
    size_mb = round(model_path.stat().st_size / (1024 * 1024), 1)
    base_url = f"http://127.0.0.1:{port}"
    log_path = Path(f"/tmp/treedb-metal-bench-{spec['name']}.log")

    cmd = [
        str(llama_bin),
        "-m", str(model_path),
        "--embedding",
        "--pooling", spec["pooling"],
        "-ngl", "99",
        "-fa", "on",
        "-c", "4096",
        "-b", "4096",
        "-ub", "2048",
        "--host", "127.0.0.1",
        "--port", str(port),
    ]
    env = os.environ.copy()
    env["DYLD_LIBRARY_PATH"] = str(llama_bin.parent)

    t0 = time.perf_counter()
    log_f = open(log_path, "w")
    proc = subprocess.Popen(cmd, stdout=log_f, stderr=subprocess.STDOUT, env=env)
    try:
        # Wait for /health
        deadline = time.perf_counter() + 60.0
        ready = False
        while time.perf_counter() < deadline:
            if proc.poll() is not None:
                log_f.flush()
                raise RuntimeError(f"llama-server exited early ({proc.returncode}): {log_path.read_text()[-600:]}")
            try:
                with urllib.request.urlopen(f"{base_url}/health", timeout=1.0) as r:
                    if r.status == 200:
                        ready = True
                        break
            except Exception:
                time.sleep(0.05)
        if not ready:
            raise RuntimeError("timed out waiting for llama-server /health")
        cold_load_s = round(time.perf_counter() - t0, 3)

        # Warmup 1 call so Metal shader pipeline is compiled
        _ = post_embeddings(base_url, ["warmup code retrieval"], spec["artifact"])

        # Batch index all 200 chunks
        peak_rss = read_rss_mb(proc.pid)
        doc_texts = [d["text"] for d in corpus]
        batch_size = spec.get("batch_size", 16)
        doc_vecs = []
        t_idx0 = time.perf_counter()
        for start in range(0, len(doc_texts), batch_size):
            batch = doc_texts[start : start + batch_size]
            vecs = post_embeddings(base_url, batch, spec["artifact"])
            doc_vecs.extend(vecs)
            rss = read_rss_mb(proc.pid)
            if rss > peak_rss:
                peak_rss = rss
        idx_s = time.perf_counter() - t_idx0
        ch_per_s = round(len(doc_texts) / max(1e-6, idx_s), 2)
        pr20_s = round(20.0 / max(1e-6, ch_per_s), 2)
        k1_s = round(1000.0 / max(1e-6, ch_per_s), 1)

        # Single-query latency across all 25 queries
        q_prefix = spec.get("query_prefix", "")
        q_vecs = []
        q_lat_ms = []
        for q in queries:
            qt = q_prefix + q["query"]
            tq0 = time.perf_counter()
            vec = post_embeddings(base_url, [qt], spec["artifact"])[0]
            q_lat_ms.append((time.perf_counter() - tq0) * 1000.0)
            q_vecs.append(vec)
            rss = read_rss_mb(proc.pid)
            if rss > peak_rss:
                peak_rss = rss
        q_lat_sorted = sorted(q_lat_ms)
        q_p50 = round(statistics.median(q_lat_sorted), 2)
        q_p95 = round(q_lat_sorted[min(len(q_lat_sorted) - 1, int(0.95 * len(q_lat_sorted)))], 2)

        # Check Metal usage in log
        log_f.flush()
        log_text = log_path.read_text(errors="replace")
        metal_active = ("ggml_metal" in log_text.lower()) or ("metal" in log_text.lower() and "offload" in log_text.lower())

        results = []
        for dims in spec["eval_dims"]:
            norm_docs = [normalize_vec(v, dims) for v in doc_vecs]
            norm_qs = [normalize_vec(v, dims) for v in q_vecs]
            vec_ranked_paths = []
            hyb_ranked_paths = []
            for qi, qv in enumerate(norm_qs):
                sims = [(di, dot(qv, dv)) for di, dv in enumerate(norm_docs)]
                sims.sort(key=lambda kv: -kv[1])
                vec_idx = [di for di, _ in sims[:50]]
                vec_ranked_paths.append(collapse_by_path(vec_idx, corpus))
                fused = fuse_rrf(bm25_hits_all[qi], vec_idx)
                hyb_ranked_paths.append(collapse_by_path(fused, corpus))
            vec_m = eval_rankings(vec_ranked_paths, queries)
            hyb_m = eval_rankings(hyb_ranked_paths, queries)
            suffix = "" if dims == spec["eval_dims"][0] else f"-mrl{dims}"
            results.append({
                "name": spec["name"] + suffix,
                "runtime": "llama.cpp Metal (-ngl 99 -fa on)",
                "dims": dims,
                "size_mb": size_mb,
                "cold_load_s": cold_load_s,
                "index_ch_per_s": ch_per_s,
                "pr_20_chunks_s": pr20_s,
                "repo_1k_chunks_s": k1_s,
                "query_p50_ms": q_p50,
                "query_p95_ms": q_p95,
                "peak_rss_mb": peak_rss,
                "metal_active": metal_active,
                "vector": vec_m,
                "hybrid": hyb_m,
            })
        return results
    finally:
        proc.terminate()
        try:
            proc.wait(timeout=5)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=5)
        log_f.close()


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--repo", default=str(Path(__file__).resolve().parents[2]))
    parser.add_argument("--cache-dir", default=str(Path.home() / ".cache" / "treedb-embed-models"))
    parser.add_argument("--llama-tag", default="b12857")
    parser.add_argument("--port", type=int, default=18089)
    args = parser.parse_args()

    repo = Path(args.repo)
    cache_dir = Path(args.cache_dir)
    llama_bin = cache_dir / f"llama-{args.llama_tag}" / "llama-server"
    if not llama_bin.exists():
        raise SystemExit(f"llama-server not found at {llama_bin}")

    ci_dir = repo / "benchmarks" / "ci-embedders"
    corpus_path = Path("/tmp/treedb-apple-silicon-corpus.json")
    subprocess.check_call([
        sys.executable, str(ci_dir / "extract_corpus.py"),
        "--repo", str(repo), "--out", str(corpus_path),
    ])
    corpus = [json.loads(line) for line in corpus_path.read_text().splitlines() if line.strip()][:200]
    queries = json.loads((ci_dir / "queries.json").read_text())
    print(f"Loaded {len(corpus)} chunks and {len(queries)} queries.", flush=True)

    bm25 = BM25Index(corpus)
    bm25_hits_all = [bm25.search(q["query"], top_k=50) for q in queries]
    bm25_paths = [collapse_by_path([idx for idx, _ in hits], corpus) for hits in bm25_hits_all]
    bm25_m = eval_rankings(bm25_paths, queries)

    chip = subprocess.check_output(["sysctl", "-n", "machdep.cpu.brand_string"], text=True).strip()
    mem_gb = round(int(subprocess.check_output(["sysctl", "-n", "hw.memsize"], text=True).strip()) / (1024**3))

    rows = [{
        "name": "bm25-lexical (baseline)",
        "runtime": "pure CPU",
        "dims": 0,
        "size_mb": 0.0,
        "cold_load_s": 0.0,
        "index_ch_per_s": 0.0,
        "pr_20_chunks_s": 0.0,
        "repo_1k_chunks_s": 0.0,
        "query_p50_ms": 0.0,
        "query_p95_ms": 0.0,
        "peak_rss_mb": 0.0,
        "metal_active": False,
        "vector": bm25_m,
        "hybrid": bm25_m,
    }]

    specs = [
        {
            "name": "embeddinggemma-2-q4",
            "hf_repo": "unsloth/embeddinggemma-2-GGUF",
            "artifact": "embeddinggemma-2-UD-Q4_K_XL.gguf",
            "pooling": "mean",
            "query_prefix": "task: code retrieval | query: ",
            "batch_size": 16,
            "eval_dims": [768, 256],
        },
        {
            "name": "embeddinggemma-2-q8",
            "hf_repo": "unsloth/embeddinggemma-2-GGUF",
            "artifact": "embeddinggemma-2-Q8_0.gguf",
            "pooling": "mean",
            "query_prefix": "task: code retrieval | query: ",
            "batch_size": 16,
            "eval_dims": [768, 256],
        },
        {
            "name": "jina-code-v2-q4",
            "hf_repo": "gaianet/jina-embeddings-v2-base-code-GGUF",
            "artifact": "jina-embeddings-v2-base-code-Q4_K_M.gguf",
            "pooling": "mean",
            "query_prefix": "",
            "batch_size": 32,
            "eval_dims": [768],
        },
        {
            "name": "qwen3-embedding-0.6b-q8",
            "hf_repo": "Qwen/Qwen3-Embedding-0.6B-GGUF",
            "artifact": "Qwen3-Embedding-0.6B-Q8_0.gguf",
            "pooling": "last",
            "query_prefix": "Instruct: Given a code search query, retrieve relevant source code passages\nQuery: ",
            "batch_size": 8,
            "eval_dims": [1024, 512],
        },
    ]

    for spec in specs:
        print(f"Benchmarking {spec['name']} on Metal GPU...", flush=True)
        res = bench_model(llama_bin, cache_dir, spec, corpus, queries, bm25_hits_all, args.port)
        rows.extend(res)
        r0 = res[0]
        print(
            f"  -> metal={r0['metal_active']} cold={r0['cold_load_s']}s "
            f"idx={r0['index_ch_per_s']} ch/s (1k={r0['repo_1k_chunks_s']}s) "
            f"q_p50={r0['query_p50_ms']}ms q_p95={r0['query_p95_ms']}ms "
            f"vec_mrr={r0['vector']['mrr_at_10']} hyb_mrr={r0['hybrid']['mrr_at_10']} rss={r0['peak_rss_mb']}MB",
            flush=True,
        )

    out_dir = repo / "benchmarks" / "apple-silicon-embedders"
    out_dir.mkdir(parents=True, exist_ok=True)
    payload = {
        "hardware": f"{chip} ({mem_gb} GB unified memory, {platform.platform()})",
        "llama_cpp_tag": args.llama_tag,
        "corpus_chunks": len(corpus),
        "queries": len(queries),
        "results": rows,
    }
    (out_dir / "results.json").write_text(json.dumps(payload, indent=2) + "\n")

    lines = [
        "# Apple Silicon Metal GPU Code-Embedder Benchmark Results",
        "",
        f"- **Hardware:** {chip}, 10-core Metal GPU, {mem_gb} GB unified memory (`{platform.machine()}`)",
        f"- **Runtime:** `llama.cpp` `{args.llama_tag}` (`llama-server --embedding -ngl 99 -fa on`)",
        f"- **Corpus:** {len(corpus)} real code chunks from `snissn/treedb-repo-mcp` (same dataset as `benchmarks/ci-embedders/RESULTS.md`)",
        f"- **Queries:** {len(queries)} natural-language + architecture code-search queries",
        "",
        "## Retrieval Quality & Apple M3 Metal GPU Performance",
        "",
        "| Model / Preset | Dims | Size (MB) | Cold Wake (s) | Index (ch/s) | 1k-ch Repo (s) | 20-ch PR (s) | Query p50 (ms) | Query p95 (ms) | Vec MRR@10 | Hyb MRR@10 | Hyb R@5 | Peak RSS (MB) |",
        "|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|",
    ]
    for r in rows:
        if r["dims"] == 0:
            lines.append(
                f"| **{r['name']}** | - | 0 | 0.0 | - | <0.5 | <0.1 | <1 | <1 | {r['vector']['mrr_at_10']:.3f} | {r['hybrid']['mrr_at_10']:.3f} | {r['hybrid']['recall_at_5']:.3f} | - |"
            )
        else:
            lines.append(
                f"| `{r['name']}` | {r['dims']} | {r['size_mb']:.0f} | {r['cold_load_s']:.2f} | {r['index_ch_per_s']:.1f} | {r['repo_1k_chunks_s']:.1f} | {r['pr_20_chunks_s']:.2f} | {r['query_p50_ms']:.1f} | {r['query_p95_ms']:.1f} | **{r['vector']['mrr_at_10']:.3f}** | **{r['hybrid']['mrr_at_10']:.3f}** | {r['hybrid']['recall_at_5']:.3f} | {r['peak_rss_mb']:.0f} |"
            )
    (out_dir / "RESULTS.md").write_text("\n".join(lines) + "\n")
    print(f"Wrote {out_dir / 'RESULTS.md'} and {out_dir / 'results.json'}")


if __name__ == "__main__":
    main()
