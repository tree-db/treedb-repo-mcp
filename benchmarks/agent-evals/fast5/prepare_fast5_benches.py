#!/usr/bin/env python3
import concurrent.futures
import json
import re
import subprocess
import time
import urllib.request
from pathlib import Path

SCRATCH = Path(__file__).resolve().parent
META_DIR = Path("/tmp/fast5_bench_meta/csb")
REPOS_DIR = Path("/tmp/fast5_bench_repos")
MANIFEST_PATH = SCRATCH / "fast5_manifest.json"

CSB_TASKS = [
    ("ccx-migration-289", "benchmarks/csb_org_migration/ccx-migration-289", "sg-evals/bazel--8.0.0"),
    ("ccx-platform-291", "benchmarks/csb_org_platform/ccx-platform-291", "sg-evals/elasticsearch--v8.17.0"),
    ("ccx-crossorg-295", "benchmarks/csb_org_crossorg/ccx-crossorg-295", "sg-evals/cockroach--v24.3.0"),
    ("ccx-crossorg-288", "benchmarks/csb_org_crossorg/ccx-crossorg-288", "sg-evals/beam--v2.62.0"),
    ("ccx-compliance-286", "benchmarks/csb_org_compliance/ccx-compliance-286", "sg-evals/tidb--v8.5.0"),
]

_size_cache = {}


def gh_repo_size_kb(repo: str) -> int:
    if repo in _size_cache:
        return _size_cache[repo]
    try:
        req = urllib.request.Request(f"https://api.github.com/repos/{repo}", headers={"User-Agent": "treedb-fast5"})
        d = json.loads(urllib.request.urlopen(req, timeout=10).read().decode())
        sz = int(d.get("size", 9999999))
    except Exception:
        sz = 9999999
    _size_cache[repo] = sz
    return sz


def extract_patch_files(patch: str) -> list:
    files = sorted(set(re.findall(r"diff --git a/(\S+) b/\S+", patch or "")))
    return [f.lstrip("/") for f in files]


def extract_patch_symbols(patch: str) -> list:
    syms = set()
    for m in re.finditer(r"@@ .* @@\s+(?:async\s+)?(?:def|class|func|interface|type|public|private|protected)\s+(?:\([^)]+\)\s+)?([A-Za-z_][A-Za-z0-9_]+)", patch or ""):
        syms.add(m.group(1))
    for m in re.finditer(r"^[+-]\s*(?:async\s+)?(?:def|class|func|interface|type)\s+(?:\([^)]+\)\s+)?([A-Za-z_][A-Za-z0-9_]+)", patch or "", re.M):
        syms.add(m.group(1))
    return sorted(syms)[:30]


def fetch_hf_rows(dataset: str, config: str, length: int = 100) -> list:
    url = f"https://datasets-server.huggingface.co/rows?dataset={dataset}&config={config}&split=test&offset=0&length={length}"
    d = json.loads(urllib.request.urlopen(url, timeout=20).read().decode())
    return [r["row"] for r in d.get("rows", [])]


def pick_top_multifile(rows: list, max_size_kb: int, limit: int = 5, distinct_repos: bool = True, min_files: int = 4) -> list:
    scored = []
    for r in rows:
        files = extract_patch_files(r.get("patch", ""))
        if len(files) < min_files:
            continue
        scored.append((len(files), r["repo"], r["instance_id"], r, files))
    scored.sort(key=lambda x: (-x[0], x[2]))

    picked = []
    seen_repos = set()
    for nf, repo, iid, r, files in scored:
        if distinct_repos and repo in seen_repos:
            continue
        sz = gh_repo_size_kb(repo)
        if sz > max_size_kb:
            print(f"  skip {repo} ({sz/1024:.1f} MiB > {max_size_kb/1024:.0f} MiB)", flush=True)
            continue
        seen_repos.add(repo)
        picked.append((nf, repo, iid, r, files, sz))
        if len(picked) >= limit:
            break
    if len(picked) < limit and distinct_repos:
        # Fallback: allow multiple tasks from fast repos if <5 distinct fast repos exist
        seen_ids = {x[2] for x in picked}
        for nf, repo, iid, r, files in scored:
            if iid in seen_ids:
                continue
            sz = gh_repo_size_kb(repo)
            if sz > max_size_kb:
                continue
            seen_ids.add(iid)
            picked.append((nf, repo, iid, r, files, sz))
            if len(picked) >= limit:
                break
    return picked


def prepare_csb() -> list:
    tasks = []
    for tid, tpath, repo in CSB_TASKS:
        tdir = META_DIR / tid
        tdir.mkdir(parents=True, exist_ok=True)
        base = f"https://raw.githubusercontent.com/sourcegraph/CodeScaleBench/main/{tpath}"
        for rel, dst_name in [
            ("instruction.md", "instruction.md"),
            ("tests/task_spec.json", "task_spec.json"),
            ("tests/oracle_checks.py", "oracle_checks.py"),
        ]:
            dst = tdir / dst_name
            if not dst.exists():
                data = urllib.request.urlopen(f"{base}/{rel}", timeout=20).read()
                dst.write_bytes(data)
        slug = repo.replace("/", "__")
        tasks.append({
            "suite": "codescalebench",
            "task_id": tid,
            "repo": repo,
            "repo_slug": slug,
            "base_commit": "",
            "clone_mode": "sg_evals",
            "meta_dir": str(tdir),
            "instruction": (tdir / "instruction.md").read_text(encoding="utf-8"),
        })
    return tasks


def stage_checkout(task: dict) -> tuple:
    slug = task["repo_slug"]
    dst = REPOS_DIR / slug
    marker = dst / ".checkout_ok"
    if marker.exists():
        return (slug, 0.0, "cached")
    t0 = time.perf_counter()
    if dst.exists():
        subprocess.run(["rm", "-rf", str(dst)], check=True)
    dst.parent.mkdir(parents=True, exist_ok=True)
    repo = task["repo"]
    if task["clone_mode"] == "sg_evals":
        subprocess.run(
            ["git", "clone", "--depth", "1", "--quiet", f"https://github.com/{repo}.git", str(dst)],
            check=True,
            timeout=120,
        )
    else:
        sha = task["base_commit"]
        subprocess.run(["git", "init", "-q", str(dst)], check=True)
        subprocess.run(["git", "-C", str(dst), "remote", "add", "origin", f"https://github.com/{repo}.git"], check=True)
        subprocess.run(["git", "-C", str(dst), "fetch", "--depth", "1", "--filter=blob:none", "-q", "origin", sha], check=True, timeout=120)
        subprocess.run(["git", "-C", str(dst), "checkout", "-q", "--detach", "FETCH_HEAD"], check=True, timeout=120)
    marker.write_text("ok\n", encoding="utf-8")
    return (slug, round(time.perf_counter() - t0, 2), "cloned")


def main():
    reselect = "--reselect" in sys.argv[1:]
    print("1. Preparing CodeScaleBench (N=5)...", flush=True)
    csb = prepare_csb()

    if MANIFEST_PATH.exists() and not reselect:
        all_tasks = json.loads(MANIFEST_PATH.read_text(encoding="utf-8")).get("tasks", [])
        print(f"Using committed manifest {MANIFEST_PATH} ({len(all_tasks)} tasks). Staging shallow checkouts...", flush=True)
    else:
        print("2. Selecting ScaleAI/SWE-bench_Pro [hard] (N=5)...", flush=True)
        pro_rows = fetch_hf_rows("ScaleAI/SWE-bench_Pro", "hard", 60)
        pro_picked = pick_top_multifile(pro_rows, max_size_kb=350000, limit=5, distinct_repos=True, min_files=4)
        swebench_pro = []
        for nf, repo, iid, r, files, sz in pro_picked:
            sha = r["base_commit"]
            slug = f"{repo.replace('/', '__')}__{sha[:10]}"
            print(f"  [SWE-Pro] {iid[:45]} | {repo} ({sz/1024:.1f} MiB, {r.get('repo_language')}) | {nf} gold files", flush=True)
            swebench_pro.append({
                "suite": "swebench_pro_hard",
                "task_id": iid,
                "repo": repo,
                "language": r.get("repo_language", ""),
                "repo_slug": slug,
                "base_commit": sha,
                "clone_mode": "commit",
                "problem_statement": r.get("problem_statement", "")[:6000],
                "gold_files": files,
                "gold_symbols": extract_patch_symbols(r.get("patch", "")),
            })

        print("3. Selecting AmazonScience/SWE-PolyBench_Verified (N=5)...", flush=True)
        poly_rows = fetch_hf_rows("AmazonScience/SWE-PolyBench_Verified", "default", 100)
        poly_picked = pick_top_multifile(poly_rows, max_size_kb=300000, limit=5, distinct_repos=True, min_files=4)
        swe_poly = []
        for nf, repo, iid, r, files, sz in poly_picked:
            sha = r["base_commit"]
            slug = f"{repo.replace('/', '__')}__{sha[:10]}"
            print(f"  [PolyBench] {iid} | {repo} ({sz/1024:.1f} MiB) | {nf} gold files", flush=True)
            swe_poly.append({
                "suite": "swe_polybench",
                "task_id": iid,
                "repo": repo,
                "repo_slug": slug,
                "base_commit": sha,
                "clone_mode": "commit",
                "problem_statement": r.get("problem_statement", "")[:6000],
                "gold_files": files,
                "gold_symbols": extract_patch_symbols(r.get("patch", "")),
            })

        print("4. Selecting czlll/Loc-Bench_V1 (N=5)...", flush=True)
        loc_rows = fetch_hf_rows("czlll/Loc-Bench_V1", "default", 100)
        loc_picked = pick_top_multifile(loc_rows, max_size_kb=250000, limit=5, distinct_repos=True, min_files=5)
        locbench = []
        for nf, repo, iid, r, files, sz in loc_picked:
            sha = r["base_commit"]
            slug = f"{repo.replace('/', '__')}__{sha[:10]}"
            print(f"  [LocBench] {iid} | {repo} ({sz/1024:.1f} MiB, {r.get('category')}) | {nf} gold files", flush=True)
            locbench.append({
                "suite": "locbench_v1",
                "task_id": iid,
                "repo": repo,
                "category": r.get("category", ""),
                "repo_slug": slug,
                "base_commit": sha,
                "clone_mode": "commit",
                "problem_statement": r.get("problem_statement", "")[:6000],
                "gold_files": files,
                "gold_symbols": extract_patch_symbols(r.get("patch", "")),
            })

        all_tasks = csb + swebench_pro + swe_poly + locbench
        for name, items in (("codescalebench", csb), ("swebench_pro_hard", swebench_pro), ("swe_polybench", swe_poly), ("locbench_v1", locbench)):
            if len(items) != 5:
                raise SystemExit(f"Refusing to overwrite {MANIFEST_PATH}: suite {name} selected {len(items)} tasks (expected 5; check GitHub API rate limit)")
        MANIFEST_PATH.write_text(json.dumps({"tasks": all_tasks}, indent=2) + "\n", encoding="utf-8")
        print(f"\nWrote {MANIFEST_PATH} with {len(all_tasks)} tasks. Staging shallow checkouts...", flush=True)

        unique = {}
    for t in all_tasks:
        unique[t["repo_slug"]] = t

    with concurrent.futures.ThreadPoolExecutor(max_workers=6) as ex:
        futs = {ex.submit(stage_checkout, t): slug for slug, t in unique.items()}
        for fut in concurrent.futures.as_completed(futs):
            slug, dt, status = fut.result()
            print(f"  checkout {slug:45s} -> {status} ({dt:.2f}s)", flush=True)

    print("ALL_20_TASKS_STAGED_OK", flush=True)


if __name__ == "__main__":
    main()
