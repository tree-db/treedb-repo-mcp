#!/usr/bin/env python3
"""
Lightweight CPU-only OpenAI-compatible (/v1/embeddings + /health) server using ONNX Runtime.
Zero PyTorch required — needs only: onnxruntime, tokenizers, numpy, huggingface_hub.
Designed for GitHub Actions ubuntu-latest (4 vCPU) and local CPU indexing.
"""
import argparse
import json
import os
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import numpy as np
import onnxruntime as ort
from huggingface_hub import hf_hub_download
from tokenizers import Tokenizer


class ONNXEmbedder:
    def __init__(self, hf_repo: str, artifact: str, threads: int, max_len: int, cache_dir: str):
        self.hf_repo = hf_repo
        self.artifact = artifact
        local_dir = os.path.join(cache_dir, hf_repo.replace("/", "__"))
        os.makedirs(local_dir, exist_ok=True)
        tok_path = hf_hub_download(repo_id=hf_repo, filename="tokenizer.json", local_dir=local_dir)
        onnx_path = hf_hub_download(repo_id=hf_repo, filename=artifact, local_dir=local_dir)

        self.tok = Tokenizer.from_file(tok_path)
        self.tok.enable_truncation(max_length=max_len)
        self.tok.enable_padding(pad_id=0, pad_token="[PAD]")

        opts = ort.SessionOptions()
        opts.intra_op_num_threads = threads
        opts.inter_op_num_threads = 1
        self.sess = ort.InferenceSession(onnx_path, sess_options=opts, providers=["CPUExecutionProvider"])
        self.input_names = {i.name for i in self.sess.get_inputs()}

    def embed(self, texts: list[str], dimensions: int | None = None) -> list[list[float]]:
        if not texts:
            return []
        encs = self.tok.encode_batch(texts)
        ids = np.asarray([e.ids for e in encs], dtype=np.int64)
        mask = np.asarray([e.attention_mask for e in encs], dtype=np.int64)
        feeds = {"input_ids": ids, "attention_mask": mask}
        if "token_type_ids" in self.input_names:
            feeds["token_type_ids"] = np.zeros_like(ids, dtype=np.int64)
        outputs = self.sess.run(None, feeds)
        hidden = outputs[0].astype(np.float32)
        m = mask[:, :, None].astype(np.float32)
        pooled = (hidden * m).sum(axis=1) / np.clip(m.sum(axis=1), 1e-9, None)
        if dimensions and 0 < dimensions < pooled.shape[1]:
            pooled = pooled[:, :dimensions]
        norms = np.linalg.norm(pooled, axis=1, keepdims=True)
        norms = np.where(norms == 0, 1.0, norms)
        normed = pooled / norms
        return normed.tolist()


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--hf-repo", default="jinaai/jina-embeddings-v2-base-code")
    ap.add_argument("--artifact", default="onnx/model_quantized.onnx")
    ap.add_argument("--host", default="127.0.0.1")
    ap.add_argument("--port", type=int, default=8089)
    ap.add_argument("--threads", type=int, default=int(os.environ.get("EMBED_THREADS", os.cpu_count() or 4)))
    ap.add_argument("--max-len", type=int, default=1024)
    ap.add_argument("--cache-dir", default=os.path.expanduser("~/.cache/treedb-embed-models/onnx"))
    args = ap.parse_args()

    embedder = ONNXEmbedder(args.hf_repo, args.artifact, args.threads, args.max_len, args.cache_dir)

    class Handler(BaseHTTPRequestHandler):
        def log_message(self, fmt, *a):
            pass

        def do_GET(self):
            if self.path in ("/health", "/v1/health"):
                body = json.dumps({"status": "ok", "model": args.hf_repo, "artifact": args.artifact}).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
                return
            self.send_response(404)
            self.end_headers()

        def do_POST(self):
            if self.path not in ("/v1/embeddings", "/embeddings"):
                self.send_response(404)
                self.end_headers()
                return
            length = int(self.headers.get("Content-Length", "0"))
            raw = self.rfile.read(length)
            req = json.loads(raw.decode("utf-8"))
            inp = req.get("input", [])
            if isinstance(inp, str):
                inp = [inp]
            dims = req.get("dimensions")
            vecs = embedder.embed(inp, dimensions=int(dims) if dims else None)
            resp = {
                "object": "list",
                "model": req.get("model", args.hf_repo),
                "data": [{"object": "embedding", "index": i, "embedding": v} for i, v in enumerate(vecs)],
            }
            body = json.dumps(resp).encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

    print(f"ONNX CPU embedder listening on http://{args.host}:{args.port}/v1 ({args.hf_repo}/{args.artifact}, threads={args.threads})", flush=True)
    ThreadingHTTPServer((args.host, args.port), Handler).serve_forever()


if __name__ == "__main__":
    main()
