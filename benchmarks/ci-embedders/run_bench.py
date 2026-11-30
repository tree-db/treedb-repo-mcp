#!/usr/bin/env python3
"""
Controlled 4-vCPU CPU Code-Embedder Benchmark (GitHub Actions ubuntu-latest equivalent).

Evaluates:
  - Okapi BM25 lexical baseline
  - EmbeddingGemma 2 (Q8_0 & UD-Q4_K_XL via llama-server --embedding, 768d + MRL 256d)
  - Jina Code Embeddings V2 (INT8 ONNX via pure CPU onnxruntime; Q4_K_M GGUF via llama-server)
  - Qwen3-Embedding-0.6B (Q8_0 via llama-server --embedding, 1024d + MRL 512d)
  - Optional GPU reference (BAAI/bge-m3 via --gpu-ref-url)

Outputs JSON + Markdown report with MRR@10, Recall@1/5/10, NDCG@10 (pure vector + hybrid RRF),
4-vCPU throughput (chunks/s, projected 1k-chunk & 20-chunk PR diff time), query latency p50/p95,
cold-start time, artifact size, and peak RSS.
"""
import argparse
import json
import math
import os
import re
import signal
import statistics
import subprocess
import sys
import time
import urllib.request
from pathlib import Path

import numpy as np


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
        scores = np.zeros(self.N, dtype=np.float64)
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
        order = np.argsort(-scores)[:top_k]
        return [(int(i), float(scores[i])) for i in order if scores[i] > 0]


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


def l2_normalize(mat: np.ndarray) -> np.ndarray:
    norms = np.linalg.norm(mat, axis=1, keepdims=True)
    norms = np.where(norms == 0, 1.0, norms)
    return mat / norms


def read_rss_mb(pid: int) -> float:
    try:
        with open(f"/proc/{pid}/status", "r") as f:
            for line in f:
                if line.startswith("VmHWM:") or line.startswith("VmRSS:"):
                    kb = int(line.split()[1])
                    if line.startswith("VmHWM:"):
                        return round(kb / 1024.0, 1)
        with open(f"/proc/{pid}/status", "r") as f:
            for line in f:
                if line.startswith("VmRSS:"):
                    return round(int(line.split()[1]) / 1024.0, 1)
    except Exception:
        return 0.0
    return 0.0


def wait_health(url: str, proc: subprocess.Popen, timeout_s: int = 120):
    t0 = time.perf_counter()
    while time.perf_counter() - t0 < timeout_s:
        if proc.poll() is not None:
            raise RuntimeError(f"server exited early with code {proc.returncode}")
        try:
            with urllib.request.urlopen(url, timeout=2) as resp:
                if resp.status == 200:
                    return time.perf_counter() - t0
        except Exception:
            time.sleep(0.25)
    raise TimeoutError(f"health check timed out after {timeout_s}s: {url}")


def http_embed(base_url: str, texts: list[str], model: str = "model", batch_size: int = 16) -> np.ndarray:
    vecs = []
    for i in range(0, len(texts), batch_size):
        batch = texts[i : i + batch_size]
        payload = json.dumps({"model": model, "input": batch}).encode("utf-8")
        req = urllib.request.Request(
            f"{base_url.rstrip('/')}/embeddings",
            data=payload,
            headers={"Content-Type": "application/json"},
        )
        with urllib.request.urlopen(req, timeout=300) as resp:
            data = json.loads(resp.read().decode("utf-8"))
        items = sorted(data["data"], key=lambda x: x["index"])
        for it in items:
            vecs.append(it["embedding"])
    return l2_normalize(np.asarray(vecs, dtype=np.float32))


def evaluate_embeddings(name, meta, corpus, queries, bm25_results, doc_vecs, query_vecs, index_sec, query_lat_ms, mrl_dims=None):
    results = []
    dim_list = [doc_vecs.shape[1]] + [d for d in (mrl_dims or []) if d < doc_vecs.shape[1]]
    for d in dim_list:
        dv = l2_normalize(doc_vecs[:, :d]) if d < doc_vecs.shape[1] else doc_vecs
        qv = l2_normalize(query_vecs[:, :d]) if d < query_vecs.shape[1] else query_vecs
        sims = qv @ dv.T
        vec_ranked_paths = []
        hyb_ranked_paths = []
        for qi in range(len(queries)):
            order = np.argsort(-sims[qi])[:50].tolist()
            vec_ranked_paths.append(collapse_by_path(order, corpus))
            fused = fuse_rrf(bm25_results[qi], order)
            hyb_ranked_paths.append(collapse_by_path(fused, corpus))
        vec_metrics = eval_rankings(vec_ranked_paths, queries)
        hyb_metrics = eval_rankings(hyb_ranked_paths, queries)
        cps = len(corpus) / max(1e-6, index_sec)
        row = {
            "name": name if d == doc_vecs.shape[1] else f"{name}-mrl{d}",
            "dims": int(d),
            "runtime": meta["runtime"],
            "hf_repo": meta["hf_repo"],
            "artifact": meta["artifact"],
            "artifact_mb": meta["artifact_mb"],
            "cold_start_sec": round(meta["cold_start_sec"], 2),
            "peak_rss_mb": meta["peak_rss_mb"],
            "index_sec": round(index_sec, 2),
            "chunks_per_sec": round(cps, 2),
            "proj_1k_chunks_sec": round(1000.0 / max(1e-6, cps), 1),
            "proj_20_chunk_pr_sec": round(20.0 / max(1e-6, cps), 2),
            "query_p50_ms": round(statistics.median(query_lat_ms), 1),
            "query_p95_ms": round(sorted(query_lat_ms)[min(len(query_lat_ms) - 1, int(0.95 * len(query_lat_ms)))], 1),
            "vector": vec_metrics,
            "hybrid": hyb_metrics,
        }
        results.append(row)
    return results


def bench_llama_gguf(spec, llama_bin, models_dir, corpus, queries, bm25_results, threads, port):
    from huggingface_hub import hf_hub_download

    print(f"\n=== [{spec['name']}] Downloading {spec['hf_repo']}/{spec['artifact']} ===", flush=True)
    model_path = hf_hub_download(
        repo_id=spec["hf_repo"],
        filename=spec["artifact"],
        local_dir=str(models_dir / spec["name"]),
    )
    size_mb = round(os.path.getsize(model_path) / (1024 * 1024), 1)
    cmd = [
        str(llama_bin),
        "-m", str(model_path),
        "--embedding",
        "--pooling", spec.get("pooling", "mean"),
        "-t", str(threads),
        "-c", str(spec.get("ctx", 4096)),
        "-ub", str(spec.get("ubatch", 2048)),
        "-b", str(spec.get("batch", 2048)),
        "--host", "127.0.0.1",
        "--port", str(port),
    ]
    log_path = models_dir / f"{spec['name']}.llama.log"
    with log_path.open("w") as logf:
        proc = subprocess.Popen(cmd, stdout=logf, stderr=subprocess.STDOUT)
    try:
        cold_s = wait_health(f"http://127.0.0.1:{port}/health", proc, timeout_s=120)
        base_url = f"http://127.0.0.1:{port}/v1"
        # Warmup 1 call
        _ = http_embed(base_url, ["warmup"], batch_size=1)

        doc_texts = [
            spec["doc_fmt"].format(title=c["path"], text=c["raw_text"][:2200])
            for c in corpus
        ]
        t0 = time.perf_counter()
        doc_vecs = http_embed(base_url, doc_texts, batch_size=spec.get("http_batch", 8))
        index_sec = time.perf_counter() - t0

        q_vecs_list = []
        q_lat_ms = []
        for q in queries:
            qt = spec["query_fmt"].format(query=q["query"])
            qt0 = time.perf_counter()
            v = http_embed(base_url, [qt], batch_size=1)
            q_lat_ms.append((time.perf_counter() - qt0) * 1000.0)
            q_vecs_list.append(v[0])
        query_vecs = np.vstack(q_vecs_list)
        rss_mb = read_rss_mb(proc.pid)
    finally:
        proc.send_signal(signal.SIGTERM)
        try:
            proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait()

    meta = {
        "runtime": f"llama.cpp (-t {threads})",
        "hf_repo": spec["hf_repo"],
        "artifact": spec["artifact"],
        "artifact_mb": size_mb,
        "cold_start_sec": cold_s,
        "peak_rss_mb": rss_mb,
    }
    return evaluate_embeddings(
        spec["name"], meta, corpus, queries, bm25_results,
        doc_vecs, query_vecs, index_sec, q_lat_ms, mrl_dims=spec.get("mrl_dims"),
    )


def bench_onnx_jina(spec, models_dir, corpus, queries, bm25_results, threads):
    import onnxruntime as ort
    from huggingface_hub import hf_hub_download
    from tokenizers import Tokenizer

    print(f"\n=== [{spec['name']}] Downloading {spec['hf_repo']}/{spec['artifact']} ===", flush=True)
    local_dir = models_dir / spec["name"]
    tok_path = hf_hub_download(repo_id=spec["hf_repo"], filename="tokenizer.json", local_dir=str(local_dir))
    onnx_path = hf_hub_download(repo_id=spec["hf_repo"], filename=spec["artifact"], local_dir=str(local_dir))
    size_mb = round(os.path.getsize(onnx_path) / (1024 * 1024), 1)

    t0 = time.perf_counter()
    tok = Tokenizer.from_file(tok_path)
    tok.enable_truncation(max_length=spec.get("max_len", 1024))
    tok.enable_padding(pad_id=0, pad_token="[PAD]")
    sess_opts = ort.SessionOptions()
    sess_opts.intra_op_num_threads = threads
    sess_opts.inter_op_num_threads = 1
    sess = ort.InferenceSession(onnx_path, sess_options=sess_opts, providers=["CPUExecutionProvider"])
    input_names = {i.name for i in sess.get_inputs()}
    cold_s = time.perf_counter() - t0

    def encode_batch(texts, batch_size=8):
        out_vecs = []
        for i in range(0, len(texts), batch_size):
            encs = tok.encode_batch(texts[i : i + batch_size])
            ids = np.asarray([e.ids for e in encs], dtype=np.int64)
            mask = np.asarray([e.attention_mask for e in encs], dtype=np.int64)
            feeds = {"input_ids": ids, "attention_mask": mask}
            if "token_type_ids" in input_names:
                feeds["token_type_ids"] = np.zeros_like(ids, dtype=np.int64)
            outputs = sess.run(None, feeds)
            # Mean pool last_hidden_state (outputs[0]) with attention mask
            hidden = outputs[0].astype(np.float32)
            m = mask[:, :, None].astype(np.float32)
            pooled = (hidden * m).sum(axis=1) / np.clip(m.sum(axis=1), 1e-9, None)
            out_vecs.append(pooled)
        return l2_normalize(np.vstack(out_vecs))

    # Warmup
    _ = encode_batch(["warmup"], batch_size=1)

    doc_texts = [c["text"][:2200] for c in corpus]
    t_idx = time.perf_counter()
    doc_vecs = encode_batch(doc_texts, batch_size=8)
    index_sec = time.perf_counter() - t_idx

    q_vecs_list = []
    q_lat_ms = []
    for q in queries:
        qt0 = time.perf_counter()
        v = encode_batch([q["query"]], batch_size=1)
        q_lat_ms.append((time.perf_counter() - qt0) * 1000.0)
        q_vecs_list.append(v[0])
    query_vecs = np.vstack(q_vecs_list)
    rss_mb = read_rss_mb(os.getpid())

    meta = {
        "runtime": f"onnxruntime CPU ({threads}t)",
        "hf_repo": spec["hf_repo"],
        "artifact": spec["artifact"],
        "artifact_mb": size_mb,
        "cold_start_sec": cold_s,
        "peak_rss_mb": rss_mb,
    }
    return evaluate_embeddings(
        spec["name"], meta, corpus, queries, bm25_results,
        doc_vecs, query_vecs, index_sec, q_lat_ms,
    )


def bench_gpu_ref(base_url, model_name, corpus, queries, bm25_results):
    print(f"\n=== [bge-m3-gpu-ref] Querying {base_url} ===", flush=True)
    doc_texts = [c["text"][:2200] for c in corpus]
    t0 = time.perf_counter()
    doc_vecs = http_embed(base_url, doc_texts, model=model_name, batch_size=32)
    index_sec = time.perf_counter() - t0
    q_vecs_list, q_lat_ms = [], []
    for q in queries:
        qt0 = time.perf_counter()
        v = http_embed(base_url, [q["query"]], model=model_name, batch_size=1)
        q_lat_ms.append((time.perf_counter() - qt0) * 1000.0)
        q_vecs_list.append(v[0])
    meta = {
        "runtime": "GPU ref (RTX 5060 Ti)",
        "hf_repo": "BAAI/bge-m3",
        "artifact": "fp16-cuda",
        "artifact_mb": 2270.0,
        "cold_start_sec": 0.0,
        "peak_rss_mb": 0.0,
    }
    return evaluate_embeddings(
        "bge-m3-gpu-ref", meta, corpus, queries, bm25_results,
        doc_vecs, np.vstack(q_vecs_list), index_sec, q_lat_ms,
    )


def write_markdown(rows, bm25_metrics, out_md: Path, corpus_len: int, threads: int):
    lines = [
        "# CPU / GitHub-Runner Code-Embedder Benchmark Results",
        "",
        f"- **Corpus:** {corpus_len} real code chunks from `snissn/treedb-repo-mcp` (Go + Markdown)",
        f"- **Queries:** 25 natural-language + architecture code-search queries",
        f"- **CPU Cap:** {threads} vCPUs (`taskset -c 0-{threads-1}`, `OMP_NUM_THREADS={threads}`, `llama-server -t {threads}`, `onnxruntime intra_op={threads}`) on x86_64 Intel Core i5-11400F (GitHub `ubuntu-latest` 4-vCPU equivalent)",
        "",
        "## Retrieval Quality & 4-vCPU Performance",
        "",
        "| Model / Preset | Runtime | Dims | Size (MB) | Cold Load (s) | Index (ch/s) | 20-ch PR (s) | Query p50 (ms) | Vec MRR@10 | Vec R@5 | Hyb MRR@10 | Hyb R@5 | Peak RSS (MB) |",
        "|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|",
        f"| **bm25-lexical (baseline)** | pure CPU | - | 0 | 0.0 | - | <0.1 | <1 | {bm25_metrics['mrr_at_10']:.3f} | {bm25_metrics['recall_at_5']:.3f} | {bm25_metrics['mrr_at_10']:.3f} | {bm25_metrics['recall_at_5']:.3f} | - |",
    ]
    for r in rows:
        lines.append(
            f"| `{r['name']}` | {r['runtime']} | {r['dims']} | {r['artifact_mb']:.0f} | {r['cold_start_sec']:.1f} | "
            f"{r['chunks_per_sec']:.2f} | {r['proj_20_chunk_pr_sec']:.1f} | {r['query_p50_ms']:.0f} | "
            f"**{r['vector']['mrr_at_10']:.3f}** | {r['vector']['recall_at_5']:.3f} | "
            f"**{r['hybrid']['mrr_at_10']:.3f}** | {r['hybrid']['recall_at_5']:.3f} | {r['peak_rss_mb']:.0f} |"
        )
    out_md.write_text("\n".join(lines) + "\n", encoding="utf-8")


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--corpus", required=True)
    ap.add_argument("--queries", required=True)
    ap.add_argument("--llama-bin", required=True)
    ap.add_argument("--models-dir", required=True)
    ap.add_argument("--out-json", required=True)
    ap.add_argument("--out-md", required=True)
    ap.add_argument("--threads", type=int, default=4)
    ap.add_argument("--gpu-ref-url", default="")
    args = ap.parse_args()

    corpus = [json.loads(line) for line in Path(args.corpus).read_text().splitlines() if line.strip()]
    queries = json.loads(Path(args.queries).read_text())
    models_dir = Path(args.models_dir)
    models_dir.mkdir(parents=True, exist_ok=True)

    # 1. BM25 Baseline
    bm25 = BM25Index(corpus)
    bm25_results = [bm25.search(q["query"], top_k=50) for q in queries]
    bm25_paths = [collapse_by_path([i for i, _ in res], corpus) for res in bm25_results]
    bm25_metrics = eval_rankings(bm25_paths, queries)
    print(f"BM25 baseline: {bm25_metrics}", flush=True)

    all_rows = []
    errors = []

    llama_specs = [
        {
            "name": "embeddinggemma-2-q8",
            "hf_repo": "unsloth/embeddinggemma-2-GGUF",
            "artifact": "embeddinggemma-2-Q8_0.gguf",
            "pooling": "mean",
            "ctx": 4096,
            "query_fmt": "task: code retrieval | query: {query}",
            "doc_fmt": "title: {title} | text: {text}",
            "mrl_dims": [256],
            "http_batch": 8,
        },
        {
            "name": "embeddinggemma-2-q4",
            "hf_repo": "unsloth/embeddinggemma-2-GGUF",
            "artifact": "embeddinggemma-2-UD-Q4_K_XL.gguf",
            "pooling": "mean",
            "ctx": 4096,
            "query_fmt": "task: code retrieval | query: {query}",
            "doc_fmt": "title: {title} | text: {text}",
            "mrl_dims": [256],
            "http_batch": 8,
        },
        {
            "name": "jina-code-v2-gguf-q4",
            "hf_repo": "gaianet/jina-embeddings-v2-base-code-GGUF",
            "artifact": "jina-embeddings-v2-base-code-Q4_K_M.gguf",
            "pooling": "mean",
            "ctx": 4096,
            "query_fmt": "{query}",
            "doc_fmt": "// file: {title}\n{text}",
            "http_batch": 8,
        },
        {
            "name": "qwen3-embedding-0.6b-q8",
            "hf_repo": "Qwen/Qwen3-Embedding-0.6B-GGUF",
            "artifact": "Qwen3-Embedding-0.6B-Q8_0.gguf",
            "pooling": "last",
            "ctx": 4096,
            "query_fmt": "Instruct: Given a code search query, retrieve relevant source code passages\nQuery: {query}",
            "doc_fmt": "// file: {title}\n{text}",
            "mrl_dims": [512],
            "http_batch": 4,
        },
    ]

    port = 18090
    for spec in llama_specs:
        try:
            rows = bench_llama_gguf(spec, args.llama_bin, models_dir, corpus, queries, bm25_results, args.threads, port)
            all_rows.extend(rows)
            for r in rows:
                print(f"RESULT {r['name']}: vec_mrr={r['vector']['mrr_at_10']} hyb_mrr={r['hybrid']['mrr_at_10']} ch/s={r['chunks_per_sec']} p50={r['query_p50_ms']}ms size={r['artifact_mb']}MB", flush=True)
        except Exception as e:
            print(f"ERROR [{spec['name']}]: {e}", flush=True)
            errors.append({"name": spec["name"], "error": str(e)})
        port += 1

    # ONNX CPU INT8 Jina Code V2
    onnx_spec = {
        "name": "jina-code-v2-onnx-int8",
        "hf_repo": "jinaai/jina-embeddings-v2-base-code",
        "artifact": "onnx/model_quantized.onnx",
        "max_len": 1024,
    }
    try:
        rows = bench_onnx_jina(onnx_spec, models_dir, corpus, queries, bm25_results, args.threads)
        all_rows.extend(rows)
        for r in rows:
            print(f"RESULT {r['name']}: vec_mrr={r['vector']['mrr_at_10']} hyb_mrr={r['hybrid']['mrr_at_10']} ch/s={r['chunks_per_sec']} p50={r['query_p50_ms']}ms size={r['artifact_mb']}MB", flush=True)
    except Exception as e:
        print(f"ERROR [{onnx_spec['name']}]: {e}", flush=True)
        errors.append({"name": onnx_spec["name"], "error": str(e)})

    if args.gpu_ref_url:
        try:
            rows = bench_gpu_ref(args.gpu_ref_url, "BAAI/bge-m3", corpus, queries, bm25_results)
            all_rows.extend(rows)
            for r in rows:
                print(f"RESULT {r['name']}: vec_mrr={r['vector']['mrr_at_10']} hyb_mrr={r['hybrid']['mrr_at_10']} ch/s={r['chunks_per_sec']}", flush=True)
        except Exception as e:
            print(f"ERROR [bge-m3-gpu-ref]: {e}", flush=True)
            errors.append({"name": "bge-m3-gpu-ref", "error": str(e)})

    out_payload = {
        "corpus_chunks": len(corpus),
        "queries": len(queries),
        "threads": args.threads,
        "bm25_baseline": bm25_metrics,
        "results": all_rows,
        "errors": errors,
    }
    Path(args.out_json).write_text(json.dumps(out_payload, indent=2) + "\n", encoding="utf-8")
    write_markdown(all_rows, bm25_metrics, Path(args.out_md), len(corpus), args.threads)
    print(f"\nWrote {args.out_json} and {args.out_md}", flush=True)


if __name__ == "__main__":
    main()
