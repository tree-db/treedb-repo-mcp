#!/usr/bin/env python3
"""Deterministically extract realistic code chunks from a git repository."""
import argparse
import json
import os
from pathlib import Path


INCLUDE_EXTS = {".go", ".md"}
SKIP_DIRS = {".git", "vendor", "node_modules", "benchmarks", "packages"}


def chunk_text(text: str, chunk_size: int = 2400, overlap: int = 240):
    if len(text) <= chunk_size:
        return [text]
    chunks = []
    start = 0
    n = len(text)
    while start < n:
        end = min(n, start + chunk_size)
        # Snap to newline boundary if reasonable
        if end < n:
            nl = text.rfind("\n", start + chunk_size // 2, end)
            if nl > start:
                end = nl + 1
        chunk = text[start:end].strip()
        if chunk:
            chunks.append(chunk)
        if end >= n:
            break
        start = max(start + 1, end - overlap)
    return chunks


def extract(repo_dir: Path, out_path: Path, max_chunks: int = 300):
    files = []
    for root, dirs, filenames in os.walk(repo_dir):
        dirs[:] = sorted(d for d in dirs if d not in SKIP_DIRS and not d.startswith("."))
        for fn in sorted(filenames):
            if fn.endswith("_test.go"):
                continue
            p = Path(root) / fn
            if p.suffix not in INCLUDE_EXTS:
                continue
            rel = p.relative_to(repo_dir).as_posix()
            if rel.startswith("internal/") or rel.startswith("cmd/treedb-repo-mcp/") or rel == "README.md":
                files.append((rel, p))

    records = []
    for rel, p in files:
        try:
            content = p.read_text(encoding="utf-8", errors="replace")
        except Exception:
            continue
        if not content.strip():
            continue
        for idx, ch in enumerate(chunk_text(content)):
            records.append({
                "id": f"{rel}#{idx}",
                "path": rel,
                "ordinal": idx,
                "text": f"// file: {rel}\n{ch}",
                "raw_text": ch,
            })

    if max_chunks > 0 and len(records) > max_chunks:
        # Deterministically keep first chunks per file evenly so all files remain represented.
        by_file = {}
        for r in records:
            by_file.setdefault(r["path"], []).append(r)
        selected = []
        round_idx = 0
        while len(selected) < max_chunks:
            added = False
            for path in sorted(by_file.keys()):
                lst = by_file[path]
                if round_idx < len(lst):
                    selected.append(lst[round_idx])
                    added = True
                    if len(selected) >= max_chunks:
                        break
            if not added:
                break
            round_idx += 1
        records = selected

    out_path.parent.mkdir(parents=True, exist_ok=True)
    with out_path.open("w", encoding="utf-8") as f:
        for r in records:
            f.write(json.dumps(r, ensure_ascii=False) + "\n")
    print(f"Extracted {len(records)} chunks from {len({r['path'] for r in records})} files -> {out_path}")


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("--repo", required=True)
    ap.add_argument("--out", required=True)
    ap.add_argument("--max-chunks", type=int, default=260)
    args = ap.parse_args()
    extract(Path(args.repo), Path(args.out), args.max_chunks)
