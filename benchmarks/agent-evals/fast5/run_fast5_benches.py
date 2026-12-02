#!/usr/bin/env python3
import argparse
import concurrent.futures
import importlib.util
import json
import os
import re
import socket
import subprocess
import tempfile
import threading
import time
import urllib.error
import urllib.request
from collections import defaultdict
from pathlib import Path

SCRATCH = Path(__file__).resolve().parent
MANIFEST_PATH = SCRATCH / "fast5_manifest.json"
REPOS_DIR = Path("/tmp/fast5_bench_repos")

SKILL_SEARCH_PROMPT = (
    "## TreeDB 3-Step High-Precision Playbook (treedb-repo-mcp-search)\n"
    "You have a pre-indexed local `treedb` MCP server for this repository. Use it FIRST and finish cleanly within 6-9 turns.\n"
    "Step 1 — Discover & Trace Call Trees in Parallel (Turns 1-3):\n"
    "- Call `treedb_phrase_search(phrase=..., top_k=20, exclude_tests=true)` (returns up to 20 unique production files with enclosing symbol + source line) and `treedb_search_code(query=..., path_prefix=..., path_glob=...)` (omit `query` with `path_prefix`/`path_glob` to list all matching files in a directory/package, including `.pyx`/`.pyx.tp`/`.cue`/`.glade`/`go.mod`) for broad multi-file discovery.\n"
    "- Call `treedb_find_symbol(query=..., defs_only=true, include_body=true, top_k=5)` for exact symbol definitions + bodies + `caller_files` (production files calling that symbol/type) in 1 hop.\n"
    "- ALWAYS call `treedb_code_graph(symbols=[...], mode='call_tree', path_prefix=..., include_tests=false)` on the core symbols/classes/structs you find to trace BOTH 2-hop upstream callers AND 2-hop downstream callees across up to 8 entrypoints in ONE call — this surfaces cross-package callers, bindings, and sibling modules!\n"
    "Step 2 — Batch File Symbol Outlines & Targeted Reads (Turns 4-6):\n"
    "- Call `treedb_find_symbol(paths=[...])` on ALL candidate files in ONE call to get every file's complete AST symbol outline (`QualifiedName`, `kind`, `start_line..end_line`, `sig`) without reading whole files!\n"
    "- Batch only the few critical line windows (~50-70 lines each) into ONE `treedb_get_file_context(paths=[{'path': '...', 'start_line': ..., 'end_line': ...}, ...])` call.\n"
    "Step 3 — Submit Complete, High-Precision Answer (Turns 6-9):\n"
    "- Never dump raw `list_dir` directory listings into `files` — include only verified files that implement, configure, or call the target mechanism. When an issue/refactor fixes a shared helper, config/tracing struct, or cross-module utility, include BOTH parent config/schema/wiring files (e.g. `config.go`, `.cue`/`.json` schemas, `go.mod` when adding SDK deps) AND ALL affected non-test production call-site/binding files surfaced by `find_symbol.caller_files`, `phrase_search`, and `code_graph(mode='call_tree').impact.impacted_files`, while excluding unrelated OS/platform siblings.\n"
    "- Use the symbol naming style matching the language and task prompt: for Go methods use `Receiver.Method` (and `Type`/`Func` for types/functions); for Java/Python/Rust/C++ include the primary class/struct/trait/function names named in the prompt as well as key methods. In `chain`, include the ordered steps for EVERY subsystem/flow requested in the prompt (e.g. if a task asks about two flows such as consensus + leases/liveness or package loading + bzl execution, include ordered steps for all requested flows).\n"
)


def pick_free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


class TreeDBMCPServer:
    def __init__(self, bin_path: str, repo_dir: Path, data_dir: Path):
        self.bin_path = bin_path
        self.repo_dir = repo_dir
        self.data_dir = data_dir
        self.port = pick_free_port()
        self.url = f"http://127.0.0.1:{self.port}/mcp"
        self.sock_path = str(data_dir / "bench.sock")
        self.proc = None
        self.session_id = None
        self._req_id = 0

    def sync_if_needed(self):
        self.data_dir.mkdir(parents=True, exist_ok=True)
        marker = self.data_dir / ".synced_ok"
        if marker.exists():
            return
        t0 = time.perf_counter()
        subprocess.run(
            [self.bin_path, "sync", "--repo", str(self.repo_dir), "--data-dir", str(self.data_dir), "--no-github"],
            check=True,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            text=True,
            timeout=180,
        )
        marker.write_text(f"ok {time.perf_counter()-t0:.2f}s\n", encoding="utf-8")

    def start(self):
        self.sync_if_needed()
        if os.path.exists(self.sock_path):
            os.unlink(self.sock_path)
        self.proc = subprocess.Popen(
            [
                self.bin_path, "daemon",
                "--repo", str(self.repo_dir),
                "--data-dir", str(self.data_dir),
                "--socket", self.sock_path,
                "--http", f"127.0.0.1:{self.port}",
                "--no-watch", "--git-poll", "0", "--gh-poll", "0",
                "--no-github", "--skip-initial-sync", "--code-only",
            ],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            text=True,
        )
        deadline = time.monotonic() + 25.0
        while time.monotonic() < deadline:
            if self.proc.poll() is not None:
                err = self.proc.stderr.read() if self.proc.stderr else ""
                raise RuntimeError(f"treedb daemon exited ({self.proc.returncode}): {err[-400:]}")
            try:
                self._initialize()
                return
            except Exception:
                time.sleep(0.15)
        raise RuntimeError(f"treedb daemon timeout on {self.url}")

    def _rpc(self, method: str, params: dict = None, is_notif: bool = False):
        payload = {"jsonrpc": "2.0", "method": method}
        if not is_notif:
            self._req_id += 1
            payload["id"] = self._req_id
        if params is not None:
            payload["params"] = params
        headers = {"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
        if self.session_id:
            headers["Mcp-Session-Id"] = self.session_id
        req = urllib.request.Request(self.url, data=json.dumps(payload).encode("utf-8"), headers=headers, method="POST")
        with urllib.request.urlopen(req, timeout=30) as resp:
            sid = resp.headers.get("Mcp-Session-Id") or resp.headers.get("mcp-session-id")
            if sid:
                self.session_id = sid
            body = resp.read().decode("utf-8", errors="replace").strip()
            if is_notif or not body:
                return {}
            if body.startswith("data:") or "\ndata:" in body:
                for line in body.splitlines():
                    if line.startswith("data:"):
                        chunk = line[5:].strip()
                        if chunk:
                            return json.loads(chunk)
            return json.loads(body)

    def _initialize(self):
        self._rpc("initialize", {"protocolVersion": "2024-11-05", "capabilities": {}, "clientInfo": {"name": "fast5", "version": "1.0"}})
        self._rpc("notifications/initialized", {}, is_notif=True)

    def call_tool(self, name: str, arguments: dict, cap: int = 6000) -> str:
        resp = self._rpc("tools/call", {"name": name, "arguments": arguments})
        if "error" in resp:
            return json.dumps({"error": resp["error"]})
        content = resp.get("result", {}).get("content", [])
        parts = [c.get("text", "") for c in content if isinstance(c, dict) and c.get("type") == "text"]
        text = "\n".join(parts) if parts else json.dumps(resp.get("result", {}))
        return text[:cap]

    def stop(self):
        if self.proc and self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait()
        self.proc = None


class BenchTools:
    def __init__(self, repo_dir: Path, treedb: TreeDBMCPServer = None, namespace: str = "", branch: str = ""):
        self.repo_dir = repo_dir.resolve()
        self.treedb = treedb
        self.namespace = namespace
        self.branch = branch
        self.submitted_answer = None

    def _safe_path(self, rel: str) -> Path:
        p = (self.repo_dir / rel.lstrip("/")).resolve()
        if not str(p).startswith(str(self.repo_dir)):
            raise ValueError(f"path escapes repo: {rel}")
        return p

    def list_dir(self, path: str = ".") -> str:
        target = self._safe_path(path or ".")
        if not target.exists():
            return f"Directory not found: {path}"
        if target.is_file():
            return f"{path} is a file ({target.stat().st_size} bytes)"
        entries = sorted(os.listdir(target))[:150]
        lines = []
        for e in entries:
            if e in (".git", ".checkout_ok"):
                continue
            full = target / e
            lines.append(f"{e}/" if full.is_dir() else e)
        return "\n".join(lines) or "(empty)"

    def grep_search(self, pattern: str, path: str = ".") -> str:
        target = self._safe_path(path or ".")
        rel = str(target.relative_to(self.repo_dir)) if target != self.repo_dir else "."
        cmd = ["git", "-C", str(self.repo_dir), "grep", "-n", "-I", "-E", pattern, "--", rel]
        p = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, timeout=20)
        raw_lines = p.stdout.splitlines()
        if not raw_lines:
            return f"No matches for '{pattern}' in {path}"
        shown = raw_lines[:80]
        out = "\n".join(shown)[:5000]
        if len(raw_lines) > 80:
            out += f"\n... ({len(raw_lines) - 80} more matching lines omitted; total {len(raw_lines)} matches)"
        return out

    def read_file(self, path: str, start_line: int = 1, end_line: int = 100) -> str:
        target = self._safe_path(path)
        if not target.exists() or not target.is_file():
            return f"File not found: {path}"
        lines = target.read_text(encoding="utf-8", errors="replace").splitlines()
        s = max(1, int(start_line or 1))
        e = min(len(lines), int(end_line or (s + 99)))
        if e - s > 120:
            e = s + 120
        numbered = [f"{i}: {lines[i-1]}" for i in range(s, e + 1)]
        return f"File: {path} (lines {s}-{e} of {len(lines)})\n" + "\n".join(numbered)[:6000]

    def dispatch(self, name: str, args: dict) -> str:
        try:
            if name == "list_dir":
                return self.list_dir(args.get("path", "."))
            if name == "grep_search":
                return self.grep_search(args["pattern"], args.get("path", "."))
            if name == "read_file":
                return self.read_file(args["path"], int(args.get("start_line", 1)), int(args.get("end_line", 100)))
            if name == "submit_answer":
                self.submitted_answer = args.get("answer_json", "")
                return "Answer recorded. You may now provide a brief closing confirmation."
            if self.treedb is not None:
                if name == "treedb_search_code":
                    mode = args.get("response_mode") or "locations"
                    q = args.get("query") or ""
                    default_k = 50 if not q else 12
                    payload = {"top_k": int(args.get("top_k", default_k)), "response_mode": mode}
                    if q:
                        payload["query"] = q
                    if mode == "locations" and q:
                        payload["max_chunks_per_file"] = 1
                    elif mode == "passage":
                        payload["max_passage_runes"] = int(args.get("max_passage_runes", 450))
                    if args.get("path_prefix"):
                        payload["path_prefix"] = args["path_prefix"]
                    if args.get("path_glob"):
                        payload["path_glob"] = args["path_glob"]
                    if args.get("exclude_tests"):
                        payload["exclude_tests"] = True
                    return self.treedb.call_tool("search_code", payload, cap=5000)
                if name == "treedb_find_symbol":
                    payload = {}
                    if args.get("query"):
                        payload["query"] = args["query"]
                    if args.get("names"):
                        payload["names"] = list(args["names"])[:10]
                    if args.get("path"):
                        payload["path"] = args["path"]
                    if args.get("paths"):
                        payload["paths"] = list(args["paths"])[:24]
                    if args.get("path_prefix"):
                        payload["path_prefix"] = args["path_prefix"]
                    if "defs_only" in args:
                        payload["defs_only"] = bool(args["defs_only"])
                    elif payload.get("query") or payload.get("names"):
                        payload["defs_only"] = True
                    if args.get("top_k"):
                        payload["top_k"] = int(args["top_k"])
                    elif payload.get("query") or payload.get("names"):
                        payload["top_k"] = 12 if payload.get("names") else 8
                    else:
                        payload["top_k"] = 100
                    if args.get("include_body"):
                        payload["include_body"] = True
                    if args.get("kind"):
                        payload["kind"] = args["kind"]
                    return self.treedb.call_tool("find_symbol", payload, cap=7000)
                if name == "treedb_code_graph":
                    payload = {"mode": args.get("mode", "call_tree"), "top_k": int(args.get("top_k", 20))}
                    if args.get("symbol"):
                        payload["symbol"] = args["symbol"]
                    if args.get("symbols"):
                        payload["symbols"] = list(args["symbols"])[:8]
                    if args.get("path"):
                        payload["path"] = args["path"]
                    if args.get("path_prefix"):
                        payload["path_prefix"] = args["path_prefix"]
                    if args.get("target"):
                        payload["target"] = args["target"]
                    if args.get("depth"):
                        payload["depth"] = int(args["depth"])
                    if "include_tests" in args:
                        payload["include_tests"] = bool(args["include_tests"])
                    if args.get("include_body"):
                        payload["include_body"] = True
                    return self.treedb.call_tool("code_graph", payload, cap=6500)
                if name == "treedb_phrase_search":
                    mode = args.get("response_mode") or "locations"
                    payload = {"top_k": int(args.get("top_k", 20)), "response_mode": mode}
                    if args.get("phrase"):
                        payload["phrase"] = args["phrase"]
                    if args.get("phrases"):
                        payload["phrases"] = list(args["phrases"])[:6]
                    if mode == "locations":
                        payload["max_per_parent"] = 1
                    elif mode == "passage":
                        payload["max_passage_runes"] = int(args.get("max_passage_runes", 450))
                    if args.get("exclude_tests"):
                        payload["exclude_tests"] = True
                    return self.treedb.call_tool("phrase_search", payload, cap=5000)
                if name == "treedb_get_file_context":
                    if args.get("paths"):
                        batch_items = []
                        for item in args["paths"][:8]:
                            if isinstance(item, str):
                                batch_items.append({"path": item, "start_line": 1, "end_line": 60})
                            elif isinstance(item, dict) and item.get("path"):
                                sl = int(item.get("start_line") or 1)
                                el = int(item.get("end_line") or (sl + 59))
                                if el - sl > 80:
                                    el = sl + 80
                                batch_items.append({"path": item["path"], "start_line": sl, "end_line": el})
                        return self.treedb.call_tool("get_file_context", {"paths": batch_items}, cap=6500)
                    sl = int(args.get("start_line") or 1)
                    el = int(args.get("end_line") or (sl + 79))
                    if el - sl > 100:
                        el = sl + 100
                    return self.treedb.call_tool("get_file_context", {"path": args["path"], "start_line": sl, "end_line": el}, cap=4500)
                if name == "treedb_memory_handoff":
                    payload = {"branch": self.branch or "main", "namespace": self.namespace, "summary": args.get("summary", "")}
                    return self.treedb.call_tool("memory_handoff", payload, cap=2000)
                if name == "treedb_memory_pack":
                    payload = {"query": args.get("query", ""), "namespace": self.namespace, "branch": self.branch or "main", "max_tokens": int(args.get("max_tokens", 700))}
                    return self.treedb.call_tool("memory_pack", payload, cap=3500)
            return f"Unknown tool: {name}"
        except Exception as exc:
            return f"Tool error ({name}): {exc}"


def build_tool_decls(arm: str) -> list:
    decls = [
        {"name": "list_dir", "description": "List files and directories in a repository path.", "parameters": {"type": "OBJECT", "properties": {"path": {"type": "STRING"}}}},
        {"name": "grep_search", "description": "Run git grep -n -I -E for a regex pattern in the repository.", "parameters": {"type": "OBJECT", "properties": {"pattern": {"type": "STRING"}, "path": {"type": "STRING"}}, "required": ["pattern"]}},
        {"name": "read_file", "description": "Read a focused line range (up to 120 lines) from a repository file.", "parameters": {"type": "OBJECT", "properties": {"path": {"type": "STRING"}, "start_line": {"type": "INTEGER"}, "end_line": {"type": "INTEGER"}}, "required": ["path"]}},
        {"name": "submit_answer", "description": "Submit your final structured JSON answer string matching the required schema.", "parameters": {"type": "OBJECT", "properties": {"answer_json": {"type": "STRING"}}, "required": ["answer_json"]}},
    ]
    if arm == "treedb":
        decls += [
            {"name": "treedb_find_symbol", "description": "TreeDB AST symbol lookup (single query, batch names=[...], or batch file outlines via paths=[...]).", "parameters": {"type": "OBJECT", "properties": {"query": {"type": "STRING"}, "names": {"type": "ARRAY", "items": {"type": "STRING"}}, "path": {"type": "STRING"}, "paths": {"type": "ARRAY", "items": {"type": "STRING"}}, "path_prefix": {"type": "STRING"}, "defs_only": {"type": "BOOLEAN"}, "include_body": {"type": "BOOLEAN"}, "kind": {"type": "STRING"}, "top_k": {"type": "INTEGER"}}}},
            {"name": "treedb_code_graph", "description": "TreeDB AST call-graph: mode='call_tree' (2-hop callers+callees, supports batch symbols=[...]), summary, callers, callees, blast_radius, call_path.", "parameters": {"type": "OBJECT", "properties": {"symbol": {"type": "STRING"}, "symbols": {"type": "ARRAY", "items": {"type": "STRING"}}, "mode": {"type": "STRING"}, "path": {"type": "STRING"}, "path_prefix": {"type": "STRING"}, "target": {"type": "STRING"}, "depth": {"type": "INTEGER"}, "top_k": {"type": "INTEGER"}, "include_tests": {"type": "BOOLEAN"}, "include_body": {"type": "BOOLEAN"}}}},
            {"name": "treedb_search_code", "description": "TreeDB ranked code search OR O(1) file/directory listing (omit query and pass path_prefix/path_glob to list matching files).", "parameters": {"type": "OBJECT", "properties": {"query": {"type": "STRING"}, "response_mode": {"type": "STRING"}, "path_prefix": {"type": "STRING"}, "path_glob": {"type": "STRING"}, "exclude_tests": {"type": "BOOLEAN"}, "top_k": {"type": "INTEGER"}}}},
            {"name": "treedb_phrase_search", "description": "TreeDB exact phrase search (single phrase or batch phrases=[...]) returning up to 20 unique production-first files.", "parameters": {"type": "OBJECT", "properties": {"phrase": {"type": "STRING"}, "phrases": {"type": "ARRAY", "items": {"type": "STRING"}}, "response_mode": {"type": "STRING"}, "exclude_tests": {"type": "BOOLEAN"}, "top_k": {"type": "INTEGER"}}}},
            {"name": "treedb_get_file_context", "description": "TreeDB targeted file window reader (single path or batch paths=[{path,start_line,end_line},...]).", "parameters": {"type": "OBJECT", "properties": {"path": {"type": "STRING"}, "start_line": {"type": "INTEGER"}, "end_line": {"type": "INTEGER"}, "paths": {"type": "ARRAY", "items": {"type": "OBJECT", "properties": {"path": {"type": "STRING"}, "start_line": {"type": "INTEGER"}, "end_line": {"type": "INTEGER"}}, "required": ["path"]}}}}},
        ]
    return decls


def call_gemini_api(api_key: str, model: str, payload: dict) -> tuple:
    url = f"https://generativelanguage.googleapis.com/v1beta/models/{model}:generateContent?key={api_key}"
    data = json.dumps(payload).encode("utf-8")
    retry_sleep_s = 0.0
    for attempt in range(8):
        req = urllib.request.Request(url, data=data, headers={"Content-Type": "application/json"}, method="POST")
        try:
            with urllib.request.urlopen(req, timeout=60) as resp:
                return json.loads(resp.read().decode("utf-8")), retry_sleep_s
        except urllib.error.HTTPError as exc:
            body = exc.read().decode("utf-8", errors="replace")
            if exc.code in (429, 500, 502, 503, 504) and attempt < 7:
                s = min(2.0 * (2 ** attempt), 30.0)
                time.sleep(s)
                retry_sleep_s += s
                continue
            raise RuntimeError(f"Gemini HTTP {exc.code}: {body[:400]}")
        except Exception:
            if attempt < 7:
                s = min(2.0 * (2 ** attempt), 15.0)
                time.sleep(s)
                retry_sleep_s += s
                continue
            raise


def run_agent(api_key: str, model: str, thinking_level: str, arm: str, system_prompt: str, user_prompt: str, tools: BenchTools, max_turns: int = 14, sleep_between_turns: float = 0.0) -> dict:
    t0 = time.perf_counter()
    pacing_sleep_s = 0.0
    rate_limit_sleep_s = 0.0
    decls = build_tool_decls(arm)
    gen_cfg = {"temperature": 0.0, "maxOutputTokens": 16384}
    if thinking_level:
        gen_cfg["thinkingConfig"] = {"thinkingLevel": thinking_level.upper()}

    contents = [{"role": "user", "parts": [{"text": user_prompt}]}]
    totals = {
        "prompt_tokens": 0, "output_tokens": 0, "thought_tokens": 0, "total_tokens": 0,
        "turns": 0, "tool_calls": 0, "treedb_tool_calls": 0, "compactions": 0,
    }
    tool_counts = defaultdict(int)
    tool_bytes = defaultdict(int)
    final_text = ""

    for turn in range(1, max_turns + 1):
        if turn > 1 and sleep_between_turns > 0:
            time.sleep(sleep_between_turns)
            pacing_sleep_s += sleep_between_turns
        payload = {
            "systemInstruction": {"parts": [{"text": system_prompt}]},
            "contents": contents,
            "tools": [{"functionDeclarations": decls}],
            "generationConfig": gen_cfg,
        }
        resp, rsleep = call_gemini_api(api_key, model, payload)
        rate_limit_sleep_s += rsleep
        usage = resp.get("usageMetadata", {})
        cur_prompt = int(usage.get("promptTokenCount", 0))
        totals["turns"] += 1
        totals["prompt_tokens"] += cur_prompt
        totals["output_tokens"] += int(usage.get("candidatesTokenCount", 0))
        totals["thought_tokens"] += int(usage.get("thoughtsTokenCount", 0))
        totals["total_tokens"] += int(usage.get("totalTokenCount", 0))

        cands = resp.get("candidates", [])
        if not cands:
            break
        parts = cands[0].get("content", {}).get("parts", [])
        contents.append({"role": "model", "parts": parts})

        fn_calls = [p["functionCall"] for p in parts if "functionCall" in p]
        texts = [p.get("text", "") for p in parts if "text" in p and not p.get("thought")]
        if texts:
            final_text = "\n".join(texts).strip()
        if not fn_calls:
            break

        resp_parts = []
        for idx_fc, fc in enumerate(fn_calls):
            fname = fc["name"]
            fargs = fc.get("args", {}) or {}
            out = tools.dispatch(fname, fargs)
            if turn >= max_turns - 1 and idx_fc == len(fn_calls) - 1 and not tools.submitted_answer:
                out += "\n\n[FINAL TURN WARNING: Call submit_answer(answer_json=...) on your very next response with your complete JSON answer.]"
            totals["tool_calls"] += 1
            tool_counts[fname] += 1
            tool_bytes[fname] += len(out)
            if fname.startswith("treedb_"):
                totals["treedb_tool_calls"] += 1
            resp_parts.append({"functionResponse": {"name": fname, "response": {"output": out}}})
        contents.append({"role": "user", "parts": resp_parts})

        if tools.submitted_answer:
            break

        # Disabled dummy compaction (never wipe context without LLM-authored handoff summary)
        if False and arm == "treedb" and cur_prompt > 55000 and turn <= max_turns - 3 and totals["compactions"] < 1:
            summary_bits = f"Compacted at turn {turn} (prompt={cur_prompt} tok). Continue verification and call submit_answer."
            tools.dispatch("treedb_memory_handoff", {"summary": summary_bits})
            pack = tools.dispatch("treedb_memory_pack", {"query": user_prompt[:200], "max_tokens": 700})
            totals["compactions"] += 1
            contents = [
                {"role": "user", "parts": [{"text": f"{user_prompt}\n\n[Context compacted via TreeDB memory_pack at turn {turn}]:\n{pack}\nContinue from verified findings and call submit_answer with complete JSON."}]}
            ]

    if not tools.submitted_answer:
        if sleep_between_turns > 0:
            time.sleep(sleep_between_turns)
            pacing_sleep_s += sleep_between_turns
        submit_decl = build_tool_decls("vanilla")[-1]
        forced_payload = {
            "systemInstruction": {"parts": [{"text": system_prompt}]},
            "contents": contents + [{"role": "user", "parts": [{"text": "Turn budget reached. Call submit_answer(answer_json=...) immediately with your complete JSON answer."}]}],
            "tools": [{"functionDeclarations": [submit_decl]}],
            "toolConfig": {"functionCallingConfig": {"mode": "ANY", "allowedFunctionNames": ["submit_answer"]}},
            "generationConfig": gen_cfg,
        }
        resp, rsleep = call_gemini_api(api_key, model, forced_payload)
        rate_limit_sleep_s += rsleep
        usage = resp.get("usageMetadata", {})
        totals["turns"] += 1
        totals["prompt_tokens"] += int(usage.get("promptTokenCount", 0))
        totals["output_tokens"] += int(usage.get("candidatesTokenCount", 0))
        totals["thought_tokens"] += int(usage.get("thoughtsTokenCount", 0))
        totals["total_tokens"] += int(usage.get("totalTokenCount", 0))
        cands = resp.get("candidates", [])
        if cands:
            parts = cands[0].get("content", {}).get("parts", [])
            for p in parts:
                if "functionCall" in p and p["functionCall"].get("name") == "submit_answer":
                    tools.dispatch("submit_answer", p["functionCall"].get("args", {}) or {})
                    totals["tool_calls"] += 1
                    tool_counts["submit_answer"] += 1
            texts = [p.get("text", "") for p in parts if "text" in p and not p.get("thought")]
            if texts:
                final_text = "\n".join(texts).strip()

    raw_wall_s = time.perf_counter() - t0
    totals["paced_wall_s"] = round(raw_wall_s, 3)
    totals["rate_limit_sleep_s"] = round(rate_limit_sleep_s, 3)
    totals["wall_s"] = round(max(0.0, raw_wall_s - pacing_sleep_s - rate_limit_sleep_s), 3)
    totals["tool_counts"] = dict(tool_counts)
    totals["tool_bytes"] = dict(tool_bytes)
    return {
        "model": model,
        "thinking_level": thinking_level,
        "arm": arm,
        "submitted_answer": tools.submitted_answer or "",
        "final_text": final_text,
        "metrics": totals,
    }


def extract_json_obj(raw_submitted: str, final_text: str) -> dict:
    for src in (raw_submitted, final_text):
        if not src:
            continue
        s = src.strip()
        if s.startswith("```"):
            m = re.search(r"```(?:json)?\s*(\{.*\})\s*```", s, re.S)
            if m:
                s = m.group(1)
        try:
            obj = json.loads(s)
            if isinstance(obj, dict):
                return obj
        except Exception:
            m = re.search(r"(\{[\s\S]*\})", s)
            if m:
                try:
                    obj = json.loads(m.group(1))
                    if isinstance(obj, dict):
                        return obj
                except Exception:
                    pass
    return {}


def grade_csb(task: dict, raw_submitted: str, final_text: str) -> dict:
    obj = extract_json_obj(raw_submitted, final_text)
    if not obj:
        obj = {"files": [], "symbols": [], "chain": [], "text": final_text}
    meta_dir = Path(task["meta_dir"])
    oracle_py = meta_dir / "oracle_checks.py"
    spec_path = meta_dir / "task_spec.json"
    spec = importlib.util.spec_from_file_location(f"oracle_{task['task_id']}", str(oracle_py))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    with tempfile.NamedTemporaryFile(mode="w", suffix=".json", delete=False) as tf:
        json.dump(obj, tf, indent=2)
        ans_path = tf.name
    try:
        res = mod.run_all_checks(ans_path, str(spec_path))
    finally:
        if os.path.exists(ans_path):
            os.unlink(ans_path)
    checks = res.get("checks", {})
    f_check = checks.get("file_set_match", {})
    s_check = checks.get("symbol_resolution", {})
    c_check = checks.get("dependency_chain", {})
    comp = round(float(res.get("composite_score", 0.0)), 4)
    return {
        "score": comp,
        "pass": comp >= 0.50,
        "file_f1": round(float(f_check.get("weighted_f1", f_check.get("f1", 0.0))), 4),
        "file_recall": round(float(f_check.get("recall", 0.0)), 4),
        "symbol_recall": round(float(s_check.get("recall", 0.0)), 4),
        "chain_recall": round(float(c_check.get("chain_recall", 0.0)), 4),
        "error": res.get("error", ""),
    }


def grade_multifile(task: dict, raw_submitted: str, final_text: str) -> dict:
    obj = extract_json_obj(raw_submitted, final_text)
    gold_files = [f.lstrip("/") for f in task["gold_files"]]
    gold_set = set(gold_files)
    pred_raw = obj.get("files", [])
    pred_files = set()
    for item in pred_raw:
        if isinstance(item, dict):
            p = str(item.get("path", "")).strip().lstrip("/")
        else:
            p = str(item).strip().lstrip("/")
        if p:
            pred_files.add(p)
    if not pred_files and final_text:
        for f in re.findall(r"([A-Za-z0-9_./-]+\.[A-Za-z0-9]+)", final_text):
            if "/" in f:
                pred_files.add(f.lstrip("/"))

    matched = gold_set & pred_files
    # Also match suffix if repo prefix was included
    for gf in gold_set - matched:
        if any(pf.endswith("/" + gf) for pf in pred_files):
            matched.add(gf)
    prec = len(matched) / max(len(pred_files), 1)
    rec = len(matched) / max(len(gold_set), 1)
    f1 = (2 * prec * rec / (prec + rec)) if (prec + rec) > 0 else 0.0

    gold_syms = task.get("gold_symbols", [])
    blob = (json.dumps(obj) + "\n" + final_text).lower()
    sym_hits = [s for s in gold_syms if s.lower() in blob]
    sym_rec = len(sym_hits) / max(len(gold_syms), 1) if gold_syms else rec
    return {
        "score": round(f1, 4),
        "pass": f1 >= 0.50,
        "precision": round(prec, 4),
        "file_recall": round(rec, 4),
        "file_f1": round(f1, 4),
        "exact_all_files": (rec == 1.0),
        "symbol_recall": round(sym_rec, 4),
        "n_gold_files": len(gold_set),
        "n_pred_files": len(pred_files),
        "n_matched": len(matched),
    }


def build_prompts(task: dict, arm: str) -> tuple:
    if task["suite"] == "codescalebench":
        role = (
            "You are a senior staff engineer completing a closed-world codebase analysis task. "
            "Completeness AND precision both matter. When finished, call `submit_answer(answer_json=...)` "
            "with a valid JSON object matching the exact schema in the task instructions (`files`, `symbols`, `chain`, `text`)."
        )
        user_p = f"Repository checked out at workspace root: `{task['repo']}`\n\n{task['instruction']}"
    else:
        role = (
            "You are a senior software engineer performing comprehensive multi-file impact & root-cause localization "
            "for a complex real-world engineering issue. Many issues require modifying 4–16 files across packages. "
            "Trace ALL affected files and symbols (avoid both missing files and listing irrelevant files). "
            "When finished, call `submit_answer(answer_json=...)` with JSON: "
            '`{"files": ["relative/path1", ...], "symbols": ["Symbol1", ...], "explanation": "..."}`.'
        )
        user_p = (
            f"Repository: `{task['repo']}`\nIssue ID: `{task['task_id']}`\n\n"
            f"Problem Statement:\n{task['problem_statement']}\n\n"
            "Find ALL source files (excluding tests unless required) and key symbols that must be modified to resolve this issue, "
            "then call `submit_answer` with the JSON object."
        )
    sys_p = f"{role}\n\n{SKILL_SEARCH_PROMPT}" if arm == "treedb" else role
    return sys_p, user_p


class DaemonPool:
    def __init__(self, bin_path: str, idx_root: Path):
        self.bin_path = bin_path
        self.idx_root = idx_root
        self._lock = threading.Lock()
        self._daemons = {}

    def get(self, slug: str) -> TreeDBMCPServer:
        with self._lock:
            if slug not in self._daemons:
                srv = TreeDBMCPServer(self.bin_path, REPOS_DIR / slug, self.idx_root / slug)
                srv.start()
                self._daemons[slug] = srv
            return self._daemons[slug]

    def stop_all(self):
        with self._lock:
            for srv in self._daemons.values():
                srv.stop()
            self._daemons.clear()


def validate_preflight(tasks: list) -> None:
    """Fail fast before spending tokens if required repos or CodeScaleBench oracle assets are missing."""
    missing = []
    seen = set()
    for t in tasks:
        slug = t["repo_slug"]
        repo_dir = REPOS_DIR / slug
        if slug not in seen:
            seen.add(slug)
            if not repo_dir.exists():
                missing.append(f"missing repo checkout: {repo_dir}")
        if t.get("suite") == "codescalebench":
            meta_dir = Path(t.get("meta_dir", ""))
            for req in ("oracle_checks.py", "task_spec.json"):
                fp = meta_dir / req
                if not fp.exists():
                    missing.append(f"missing CodeScaleBench oracle asset for {t['task_id']}: {fp}")
    if missing:
        detail = "\n  - ".join(missing[:12])
        raise SystemExit(
            f"Preflight failed ({len(missing)} missing assets). Run prepare_fast5_benches.py first:\n  - {detail}"
        )


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--model", default="")
    ap.add_argument("--thinking-level", default="")
    ap.add_argument("--models", default="", help="Comma-separated model:level:out_json:work_dir specs")
    ap.add_argument("--suites", default="codescalebench,swebench_pro_hard,swe_polybench,locbench_v1")
    ap.add_argument("--arms", default="vanilla,treedb")
    ap.add_argument("--treedb-bin", default="/tmp/bench-bins/treedb-repo-mcp")
    ap.add_argument("--shared-idx-dir", default="/tmp/fast5_shared_idx")
    ap.add_argument("--work-dir", default="/tmp/fast5_work_default")
    ap.add_argument("--out", default="")
    ap.add_argument("--concurrency", type=int, default=10)
    ap.add_argument("--sleep-between-tasks", type=float, default=5.0)
    ap.add_argument("--sleep-between-turns", type=float, default=1.5)
    ap.add_argument("--limit", type=int, default=0)
    ap.add_argument("--task-filter", default="", help="Comma-separated task_id substrings to run")
    ap.add_argument("--resume", action="store_true")
    args = ap.parse_args()

    api_key = os.environ.get("GEMINI_API_KEY", "")
    if not api_key:
        raise SystemExit("GEMINI_API_KEY required")

    suites = [s.strip() for s in args.suites.split(",") if s.strip()]
    arms = [a.strip() for a in args.arms.split(",") if a.strip()]
    manifest = json.loads(MANIFEST_PATH.read_text(encoding="utf-8"))
    tasks_by_suite = defaultdict(list)
    for t in manifest["tasks"]:
        if t["suite"] in suites:
            tasks_by_suite[t["suite"]].append(t)

    model_specs = []
    if args.models:
        for item in args.models.split(","):
            m, lvl, out_p, wdir = item.strip().split(":")
            model_specs.append((m, lvl, Path(out_p), Path(wdir)))
    else:
        model_specs.append((args.model, args.thinking_level, Path(args.out), Path(args.work_dir)))

    states = {}
    write_lock = threading.Lock()
    for m, lvl, out_p, wdir in model_specs:
        tag = f"{m}-{lvl}" if lvl else m
        ex = json.loads(out_p.read_text(encoding="utf-8")) if (args.resume and out_p.exists()) else {}
        prev_meta = ex.get("meta") if isinstance(ex, dict) else None
        if prev_meta:
            prev_model = prev_meta.get("model", "")
            prev_level = prev_meta.get("thinking_level", "")
            if (prev_model and prev_model != m) or (prev_level != lvl):
                raise SystemExit(
                    f"Cannot --resume {out_p}: saved experiment ({prev_model!r}, thinking_level={prev_level!r}) "
                    f"does not match requested ({m!r}, thinking_level={lvl!r})"
                )
        ex["meta"] = {"model": m, "thinking_level": lvl, "timestamp_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())}
        ex.setdefault("suites", {})
        for s in suites:
            ex["suites"].setdefault(s, {})
            for a in arms:
                ex["suites"][s].setdefault(a, {})
        states[tag] = {"model": m, "level": lvl, "out_path": out_p, "work_dir": wdir, "data": ex}

    task_filters = [x.strip() for x in args.task_filter.split(",") if x.strip()]
    jobs = []
    for suite in suites:
        stasks = tasks_by_suite[suite][: args.limit] if args.limit else tasks_by_suite[suite]
        if task_filters:
            stasks = [t for t in stasks if any(f in t["task_id"] for f in task_filters)]
        for arm in arms:
            for m, lvl, out_p, wdir in model_specs:
                tag = f"{m}-{lvl}" if lvl else m
                for t in stasks:
                    if args.resume and t["task_id"] in states[tag]["data"]["suites"][suite][arm]:
                        continue
                    jobs.append((tag, suite, arm, t))

    validate_preflight([t for _, _, _, t in jobs])
    print(f"Running {len(jobs)} pending trials across {len(model_specs)} model(s) (concurrency={args.concurrency})...", flush=True)
    pool = DaemonPool(args.treedb_bin, Path(args.shared_idx_dir))

    task_pace_lock = threading.Lock()
    last_task_done = [0.0]

    def exec_job(job):
        tag, suite, arm, t = job
        if args.sleep_between_tasks > 0:
            with task_pace_lock:
                now = time.monotonic()
                if last_task_done[0] > 0:
                    wait_s = args.sleep_between_tasks - (now - last_task_done[0])
                    if wait_s > 0:
                        time.sleep(wait_s)
                last_task_done[0] = time.monotonic()
        st = states[tag]
        repo_dir = REPOS_DIR / t["repo_slug"]
        srv = pool.get(t["repo_slug"]) if arm == "treedb" else None
        tools = BenchTools(repo_dir, treedb=srv, namespace=f"fast5:{tag}:{t['task_id']}", branch=f"fast5/{tag}/{t['task_id']}")
        sys_p, user_p = build_prompts(t, arm)
        turn_cap = 10 if arm == "treedb" else 14
        res = run_agent(api_key, st["model"], st["level"], arm, sys_p, user_p, tools, max_turns=turn_cap, sleep_between_turns=args.sleep_between_turns)
        if args.sleep_between_tasks > 0:
            with task_pace_lock:
                last_task_done[0] = time.monotonic()
        grade = grade_csb(t, res["submitted_answer"], res["final_text"]) if suite == "codescalebench" else grade_multifile(t, res["submitted_answer"], res["final_text"])
        rec = {"task_id": t["task_id"], "repo": t["repo"], "metrics": res["metrics"], "grade": grade}
        tpath = st["work_dir"] / "trajectories" / suite / arm / f"{t['task_id'].replace('/', '__')}.json"
        tpath.parent.mkdir(parents=True, exist_ok=True)
        tpath.write_text(json.dumps({**res, "grade": grade, "task_id": t["task_id"]}, indent=2) + "\n", encoding="utf-8")
        return (tag, suite, arm, rec)

    try:
        with concurrent.futures.ThreadPoolExecutor(max_workers=args.concurrency) as ex:
            futs = {ex.submit(exec_job, j): j for j in jobs}
            done = 0
            for fut in concurrent.futures.as_completed(futs):
                job_tag, job_suite, job_arm, job_task = futs[fut]
                done += 1
                try:
                    tag, suite, arm, rec = fut.result()
                except Exception as exc:
                    print(
                        f"  [{done:2d}/{len(jobs)}] [{job_tag:24s}][{job_suite:17s}][{job_arm:7s}] "
                        f"{job_task['task_id'][:28]:28s} ERROR: {type(exc).__name__}: {exc}",
                        flush=True,
                    )
                    continue
                with write_lock:
                    st = states[tag]
                    st["data"]["suites"][suite][arm][rec["task_id"]] = rec
                    st["out_path"].write_text(json.dumps(st["data"], indent=2) + "\n", encoding="utf-8")
                g = rec["grade"]
                m = rec["metrics"]
                print(
                    f"  [{done:2d}/{len(jobs)}] [{tag:24s}][{suite:17s}][{arm:7s}] {rec['task_id'][:28]:28s} "
                    f"score={g['score']:.3f} pass={str(g['pass']):5s} frec={g['file_recall']:.2f} "
                    f"tok={m['total_tokens']:6d} turns={m['turns']:2d} wall={m['wall_s']}s",
                    flush=True,
                )
    finally:
        pool.stop_all()

    for tag, st in states.items():
        st["out_path"].write_text(json.dumps(st["data"], indent=2) + "\n", encoding="utf-8")
        print(f"WROTE {st['out_path']}", flush=True)


if __name__ == "__main__":
    main()
