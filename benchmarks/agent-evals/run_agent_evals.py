#!/usr/bin/env python3
"""
Realistic Multi-Arm & Multi-Framework Agent Evaluation Harness for TreeDB (`treedb-repo-mcp`).

Suites:
  1. orca         — Stratified N=24 ORCA-Bench (arXiv:2607.28545) SRE Root-Cause Analysis &
                    Code-Localization pilot on real `opentelemetry-demo` v2.2.0 with strictly
                    sanitized zero-leakage telemetry tools.
  2. swebench     — SWE-bench Verified N=20 multi-repo pilot (5 repos x 4 sequential issues)
                    testing real issue localization, patch validity, and cross-issue memory.
  3. token_diet_v2 — Nuanced multi-hop engineering tasks across real coding-agent frameworks
                    (Gemini 3 Flash, Claude Code CLI, Codex CLI) with exact API token accounting.

Experimental Arms:
  - arm0: Vanilla Grep/Read baseline (no TreeDB MCP, no skill)
  - arm2: Preloaded TreeDB MCP, no skill (raw tool discoverability)
  - arm4: Preloaded TreeDB MCP + treedb-repo-mcp-search skill
  - arm5: Sequential Multi-Task TreeDB MCP + search & agent-memory skills (`memory_pack` + `memory_retain`)

Supports incremental --suites, --arms, --resume, and --merge-into so completed trials are never re-run.
Writes Harbor ATIF-v1.6 compatible trajectory JSON per trial.
"""

import argparse
import concurrent.futures
import copy
import json
import os
import re
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from collections import defaultdict
from pathlib import Path

HERE = Path(__file__).resolve().parent

SKILL_SEARCH_PROMPT = (
    "## TreeDB Code Search Playbook (treedb-repo-mcp-search)\n"
    "You have a pre-indexed `treedb` MCP server for this repository.\n"
    "ALWAYS follow this tool order BEFORE running broad grep or reading whole files:\n"
    "1. Call `treedb_find_symbol(query=..., defs_only=true)` to jump straight to exact symbol definitions.\n"
    "2. Call `treedb_code_graph(symbol=..., mode='callers'|'callees'|'blast_radius'|'call_path')` for call chains and impact.\n"
    "3. Call `treedb_search_code(query=...)` for ranked code passages or `treedb_phrase_search(phrase=...)` for exact error/log strings.\n"
    "4. Call `treedb_get_file_context(path=..., start_line=..., end_line=...)` to inspect only the relevant ~40-line window.\n"
    "Avoid scanning whole directories or reading large files when TreeDB already points you to the exact file and line range.\n"
)

SKILL_MEMORY_PROMPT = (
    "## TreeDB Persistent Agent Memory Playbook (treedb-agent-memory)\n"
    "You have persistent cross-task memory backed by TreeDB (`treedb_memory_pack` and `treedb_memory_retain`).\n"
    "1. At the START of the task, call `treedb_memory_pack(query=...)` with key services/symbols/error terms to recall verified architecture facts, file locations, and prior root causes from earlier tasks in this repo.\n"
    "2. Verify any recalled claim against the current code before citing it.\n"
    "3. BEFORE giving your final answer, call `treedb_memory_retain(title=..., content=..., kind='architecture'|'decision'|'gotcha', linked_paths=[...])` to save 1 concise, durable repo mapping or fault-mechanism invariant that will help future tasks on this codebase.\n"
)


def pick_free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


class TreeDBMCPServer:
    """Manages a local `treedb-repo-mcp daemon --http` instance + Streamable HTTP MCP client."""

    def __init__(self, bin_path: str, repo_dir: Path, data_dir: Path, port: int = 0):
        self.bin_path = bin_path
        self.repo_dir = repo_dir
        self.data_dir = data_dir
        self.port = port or pick_free_port()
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
        subprocess.run(
            [self.bin_path, "sync", "--repo", str(self.repo_dir), "--data-dir", str(self.data_dir), "--no-github"],
            check=True,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            text=True,
        )
        marker.write_text("ok\n", encoding="utf-8")

    def start(self):
        self.sync_if_needed()
        if os.path.exists(self.sock_path):
            os.unlink(self.sock_path)
        self.proc = subprocess.Popen(
            [
                self.bin_path,
                "daemon",
                "--repo",
                str(self.repo_dir),
                "--data-dir",
                str(self.data_dir),
                "--socket",
                self.sock_path,
                "--http",
                f"127.0.0.1:{self.port}",
                "--no-watch",
                "--git-poll",
                "0",
                "--gh-poll",
                "0",
                "--no-github",
                "--skip-initial-sync",
            ],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            text=True,
        )
        deadline = time.monotonic() + 20.0
        while time.monotonic() < deadline:
            if self.proc.poll() is not None:
                err = self.proc.stderr.read() if self.proc.stderr else ""
                raise RuntimeError(f"treedb daemon exited early ({self.proc.returncode}): {err[-400:]}")
            try:
                self._initialize()
                return
            except Exception:
                time.sleep(0.15)
        raise RuntimeError(f"treedb daemon did not become ready on {self.url}")

    def _rpc(self, method: str, params: dict = None, is_notif: bool = False):
        payload = {"jsonrpc": "2.0", "method": method}
        if not is_notif:
            self._req_id += 1
            payload["id"] = self._req_id
        if params is not None:
            payload["params"] = params
        headers = {
            "Content-Type": "application/json",
            "Accept": "application/json, text/event-stream",
        }
        if self.session_id:
            headers["Mcp-Session-Id"] = self.session_id
        req = urllib.request.Request(
            self.url,
            data=json.dumps(payload).encode("utf-8"),
            headers=headers,
            method="POST",
        )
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
        self._rpc(
            "initialize",
            {
                "protocolVersion": "2024-11-05",
                "capabilities": {},
                "clientInfo": {"name": "treedb-agent-evals", "version": "1.0"},
            },
        )
        self._rpc("notifications/initialized", {}, is_notif=True)

    def call_tool(self, name: str, arguments: dict) -> str:
        resp = self._rpc("tools/call", {"name": name, "arguments": arguments})
        if "error" in resp:
            return json.dumps({"error": resp["error"]})
        content = resp.get("result", {}).get("content", [])
        parts = [c.get("text", "") for c in content if isinstance(c, dict) and c.get("type") == "text"]
        text = "\n".join(parts) if parts else json.dumps(resp.get("result", {}))
        return text[:12000]

    def stop(self):
        if self.proc and self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait()
        self.proc = None


class LocalRepoTools:
    """Standard vanilla coding-agent filesystem/grep tools + optional TreeDB MCP & ORCA telemetry."""

    def __init__(
        self,
        repo_dir: Path,
        treedb: TreeDBMCPServer = None,
        orca_telemetry: dict = None,
        git_ref: str = "",
        memory_namespace: str = "",
        memory_branch: str = "",
    ):
        self.repo_dir = repo_dir.resolve()
        self.treedb = treedb
        self.orca_telemetry = orca_telemetry
        self.git_ref = git_ref
        self.memory_namespace = memory_namespace
        self.memory_branch = memory_branch

    def _safe_path(self, rel: str) -> Path:
        p = (self.repo_dir / rel.lstrip("/")).resolve()
        if not str(p).startswith(str(self.repo_dir)):
            raise ValueError(f"path escapes repo: {rel}")
        return p

    def list_dir(self, path: str = ".") -> str:
        rel = (path or ".").strip().strip("/")
        if self.git_ref:
            spec = f"{self.git_ref}:{rel}" if rel and rel != "." else self.git_ref
            p = subprocess.run(
                ["git", "-C", str(self.repo_dir), "ls-tree", spec],
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                timeout=15,
            )
            if p.returncode != 0:
                return f"Directory not found at {self.git_ref}: {path}"
            lines = []
            for ln in p.stdout.splitlines()[:120]:
                parts = ln.split("\t", 1)
                if len(parts) == 2:
                    meta, name = parts
                    lines.append(f"{name}/" if " tree " in meta else name)
            return "\n".join(sorted(lines)) or "(empty)"
        target = self._safe_path(path or ".")
        if not target.exists():
            return f"Directory not found: {path}"
        if target.is_file():
            return f"{path} is a file ({target.stat().st_size} bytes)"
        entries = sorted(os.listdir(target))[:120]
        lines = []
        for e in entries:
            if e == ".git":
                continue
            full = target / e
            lines.append(f"{e}/" if full.is_dir() else e)
        return "\n".join(lines) or "(empty)"

    def grep_search(self, pattern: str, path: str = ".", max_results: int = 40) -> str:
        rel = (path or ".").strip().lstrip("/") or "."
        if self.git_ref:
            cmd = ["git", "-C", str(self.repo_dir), "grep", "-n", "-I", "--max-count", "5", pattern, self.git_ref, "--", rel]
            p = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, timeout=15)
            raw_lines = p.stdout.splitlines()
            prefix = f"{self.git_ref}:"
            lines = [ln[len(prefix):] if ln.startswith(prefix) else ln for ln in raw_lines[:max_results]]
        else:
            target = self._safe_path(path or ".")
            cmd = ["git", "-C", str(self.repo_dir), "grep", "-n", "-I", "--max-count", "5", pattern, "--", str(target.relative_to(self.repo_dir)) if target != self.repo_dir else "."]
            p = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, timeout=15)
            raw_lines = p.stdout.splitlines()
            lines = raw_lines[:max_results]
        if not lines:
            return f"No matches for '{pattern}' in {path}"
        out = "\n".join(lines)
        if len(raw_lines) > max_results:
            out += f"\n... ({len(raw_lines) - max_results} more lines omitted)"
        return out[:10000]

    def read_file(self, path: str, start_line: int = 1, end_line: int = 120) -> str:
        rel = path.strip().lstrip("/")
        if self.git_ref:
            p = subprocess.run(
                ["git", "-C", str(self.repo_dir), "show", f"{self.git_ref}:{rel}"],
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                timeout=15,
            )
            if p.returncode != 0:
                return f"File not found at {self.git_ref}: {path}"
            lines = p.stdout.splitlines()
        else:
            target = self._safe_path(path)
            if not target.exists() or not target.is_file():
                return f"File not found: {path}"
            lines = target.read_text(encoding="utf-8", errors="replace").splitlines()
        s = max(1, int(start_line or 1))
        e = min(len(lines), int(end_line or (s + 119)))
        if e - s > 200:
            e = s + 200
        numbered = [f"{i}: {lines[i-1]}" for i in range(s, e + 1)]
        return f"File: {path} (lines {s}-{e} of {len(lines)})\n" + "\n".join(numbered)[:12000]

    def git_log(self, path: str = "", limit: int = 10) -> str:
        cmd = ["git", "-C", str(self.repo_dir), "log", f"-n{min(int(limit or 10), 20)}", "--oneline"]
        if path:
            cmd += ["--", path]
        p = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, timeout=10)
        return p.stdout.strip() or "(no commits)"

    # Sanitized ORCA telemetry tools
    def list_services(self) -> str:
        src = self.repo_dir / "src"
        if src.exists():
            svcs = sorted(d.name for d in src.iterdir() if d.is_dir())
            return json.dumps({"services": svcs})
        return json.dumps({"services": []})

    def query_anomalous_metrics(self, service: str = "") -> str:
        metrics = (self.orca_telemetry or {}).get("metrics", [])
        if service:
            s = service.lower()
            filtered = [m for m in metrics if s in json.dumps(m).lower()]
            return json.dumps({"service_filter": service, "anomalous_metrics": filtered}, indent=2)[:10000]
        return json.dumps({"anomalous_metrics": metrics}, indent=2)[:10000]

    def query_error_logs(self, service: str = "", keyword: str = "") -> str:
        logs = (self.orca_telemetry or {}).get("logs", [])
        out = []
        for lg in logs:
            blob = json.dumps(lg).lower()
            if service and service.lower() not in blob:
                continue
            if keyword and keyword.lower() not in blob:
                continue
            out.append(lg)
        return json.dumps({"logs": out}, indent=2)[:10000]

    def dispatch(self, name: str, args: dict) -> str:
        try:
            if name == "list_dir":
                return self.list_dir(args.get("path", "."))
            if name == "grep_search":
                return self.grep_search(args["pattern"], args.get("path", "."), int(args.get("max_results", 40)))
            if name == "read_file":
                return self.read_file(args["path"], int(args.get("start_line", 1)), int(args.get("end_line", 120)))
            if name == "git_log":
                return self.git_log(args.get("path", ""), int(args.get("limit", 10)))
            if name == "list_services":
                return self.list_services()
            if name == "query_anomalous_metrics":
                return self.query_anomalous_metrics(args.get("service", ""))
            if name == "query_error_logs":
                return self.query_error_logs(args.get("service", ""), args.get("keyword", ""))
            # Live TreeDB MCP tools
            if self.treedb is not None:
                ref_kw = {"ref": self.git_ref} if self.git_ref else {}
                if name == "treedb_search_code":
                    return self.treedb.call_tool("search_code", {"query": args["query"], "top_k": int(args.get("top_k", 8)), "response_mode": "passage", **ref_kw})
                if name == "treedb_find_symbol":
                    return self.treedb.call_tool("find_symbol", {"query": args["query"], "defs_only": bool(args.get("defs_only", True)), "top_k": int(args.get("top_k", 10)), **ref_kw})
                if name == "treedb_code_graph":
                    payload = {"symbol": args["symbol"], "mode": args.get("mode", "callers"), "top_k": int(args.get("top_k", 20)), **ref_kw}
                    if args.get("target"):
                        payload["target"] = args["target"]
                    if args.get("depth"):
                        payload["depth"] = int(args["depth"])
                    return self.treedb.call_tool("code_graph", payload)
                if name == "treedb_phrase_search":
                    return self.treedb.call_tool("phrase_search", {"phrase": args["phrase"], "top_k": int(args.get("top_k", 8)), **ref_kw})
                if name == "treedb_get_file_context":
                    return self.treedb.call_tool("get_file_context", {"path": args["path"], "start_line": int(args.get("start_line", 1)), "end_line": int(args.get("end_line", 80)), **ref_kw})
                if name == "treedb_memory_pack":
                    payload = {"query": args.get("query", ""), "max_tokens": int(args.get("max_tokens", 600))}
                    if self.memory_namespace:
                        payload["namespace"] = self.memory_namespace
                    if self.memory_branch:
                        payload["branch"] = self.memory_branch
                    return self.treedb.call_tool("memory_pack", payload)
                if name == "treedb_memory_handoff":
                    payload = {
                        "branch": self.memory_branch or "main",
                        "summary": args.get("summary", ""),
                    }
                    if self.memory_namespace:
                        payload["namespace"] = self.memory_namespace
                    if args.get("next_steps"):
                        payload["next_steps"] = args["next_steps"]
                    if args.get("linked_paths"):
                        payload["linked_paths"] = args["linked_paths"]
                    return self.treedb.call_tool("memory_handoff", payload)
                if name == "treedb_memory_retain":
                    payload = {
                        "title": args.get("title", "Note"),
                        "body": args.get("body") or args.get("content") or "",
                        "kind": args.get("kind", "fact"),
                    }
                    if self.memory_namespace:
                        payload["namespace"] = self.memory_namespace
                    if args.get("linked_paths"):
                        payload["linked_paths"] = args["linked_paths"]
                    return self.treedb.call_tool("memory_retain", payload)
            return f"Unknown tool: {name}"
        except Exception as exc:
            return f"Tool error ({name}): {exc}"


def build_gemini_tool_decls(arm: str, include_orca_telemetry: bool) -> list:
    decls = [
        {
            "name": "list_dir",
            "description": "List files and subdirectories in a repository path.",
            "parameters": {"type": "OBJECT", "properties": {"path": {"type": "STRING"}}},
        },
        {
            "name": "grep_search",
            "description": "Run git grep for a pattern in the repository.",
            "parameters": {
                "type": "OBJECT",
                "properties": {
                    "pattern": {"type": "STRING"},
                    "path": {"type": "STRING"},
                    "max_results": {"type": "INTEGER"},
                },
                "required": ["pattern"],
            },
        },
        {
            "name": "read_file",
            "description": "Read a line range from a repository file.",
            "parameters": {
                "type": "OBJECT",
                "properties": {
                    "path": {"type": "STRING"},
                    "start_line": {"type": "INTEGER"},
                    "end_line": {"type": "INTEGER"},
                },
                "required": ["path"],
            },
        },
        {
            "name": "git_log",
            "description": "Show recent git commit summaries.",
            "parameters": {
                "type": "OBJECT",
                "properties": {"path": {"type": "STRING"}, "limit": {"type": "INTEGER"}},
            },
        },
    ]
    if include_orca_telemetry:
        decls += [
            {
                "name": "list_services",
                "description": "List microservices in the OpenTelemetry Demo deployment.",
                "parameters": {"type": "OBJECT", "properties": {}},
            },
            {
                "name": "query_anomalous_metrics",
                "description": "Query anomalous Prometheus metrics observed during the incident window, optionally filtered by service name.",
                "parameters": {"type": "OBJECT", "properties": {"service": {"type": "STRING"}}},
            },
            {
                "name": "query_error_logs",
                "description": "Query anomalous/error OpenTelemetry logs observed during the incident window, optionally filtered by service or keyword.",
                "parameters": {
                    "type": "OBJECT",
                    "properties": {"service": {"type": "STRING"}, "keyword": {"type": "STRING"}},
                },
            },
        ]
    if arm in ("arm2", "arm4", "arm5", "arm5_scoped"):
        decls += [
            {
                "name": "treedb_search_code",
                "description": "TreeDB ranked lexical+semantic code passage search across the indexed repository.",
                "parameters": {
                    "type": "OBJECT",
                    "properties": {"query": {"type": "STRING"}, "top_k": {"type": "INTEGER"}},
                    "required": ["query"],
                },
            },
            {
                "name": "treedb_find_symbol",
                "description": "TreeDB AST symbol definition lookup (exact/prefix, defs_only=true by default).",
                "parameters": {
                    "type": "OBJECT",
                    "properties": {"query": {"type": "STRING"}, "defs_only": {"type": "BOOLEAN"}, "top_k": {"type": "INTEGER"}},
                    "required": ["query"],
                },
            },
            {
                "name": "treedb_code_graph",
                "description": "TreeDB AST call-graph traversal: mode in callers|callees|blast_radius|call_path|summary.",
                "parameters": {
                    "type": "OBJECT",
                    "properties": {
                        "symbol": {"type": "STRING"},
                        "mode": {"type": "STRING"},
                        "target": {"type": "STRING"},
                        "depth": {"type": "INTEGER"},
                    },
                    "required": ["symbol", "mode"],
                },
            },
            {
                "name": "treedb_phrase_search",
                "description": "TreeDB exact quoted phrase search for error messages, log strings, or identifiers.",
                "parameters": {
                    "type": "OBJECT",
                    "properties": {"phrase": {"type": "STRING"}, "top_k": {"type": "INTEGER"}},
                    "required": ["phrase"],
                },
            },
            {
                "name": "treedb_get_file_context",
                "description": "TreeDB targeted line-window reader for a repository file.",
                "parameters": {
                    "type": "OBJECT",
                    "properties": {
                        "path": {"type": "STRING"},
                        "start_line": {"type": "INTEGER"},
                        "end_line": {"type": "INTEGER"},
                    },
                    "required": ["path"],
                },
            },
        ]
    if arm in ("arm5", "arm5_scoped"):
        decls += [
            {
                "name": "treedb_memory_pack",
                "description": "Recall scoped TreeDB working memory and active handoff for this incident/issue.",
                "parameters": {
                    "type": "OBJECT",
                    "properties": {"query": {"type": "STRING"}, "max_tokens": {"type": "INTEGER"}},
                    "required": ["query"],
                },
            },
            {
                "name": "treedb_memory_handoff",
                "description": "Save a structured incident/issue-scoped handoff (summary, linked_paths, next_steps) into TreeDB for the fresh-context resolver.",
                "parameters": {
                    "type": "OBJECT",
                    "properties": {
                        "summary": {"type": "STRING"},
                        "linked_paths": {"type": "ARRAY", "items": {"type": "STRING"}},
                        "next_steps": {"type": "ARRAY", "items": {"type": "STRING"}},
                    },
                    "required": ["summary"],
                },
            },
            {
                "name": "treedb_memory_retain",
                "description": "Persist a concise, verified fact or code anchor into this incident/issue's scoped TreeDB memory.",
                "parameters": {
                    "type": "OBJECT",
                    "properties": {
                        "title": {"type": "STRING"},
                        "body": {"type": "STRING"},
                        "kind": {"type": "STRING"},
                        "linked_paths": {"type": "ARRAY", "items": {"type": "STRING"}},
                    },
                    "required": ["title", "body"],
                },
            },
        ]
    return decls


def call_gemini_api(api_key: str, model: str, payload: dict) -> dict:
    url = f"https://generativelanguage.googleapis.com/v1beta/models/{model}:generateContent?key={api_key}"
    data = json.dumps(payload).encode("utf-8")
    for attempt in range(5):
        req = urllib.request.Request(url, data=data, headers={"Content-Type": "application/json"}, method="POST")
        try:
            with urllib.request.urlopen(req, timeout=90) as resp:
                return json.loads(resp.read().decode("utf-8"))
        except urllib.error.HTTPError as exc:
            body = exc.read().decode("utf-8", errors="replace")
            if exc.code in (429, 500, 503) and attempt < 4:
                time.sleep(2.0 * (2 ** attempt))
                continue
            raise RuntimeError(f"Gemini HTTP {exc.code}: {body[:400]}")
        except Exception:
            if attempt < 4:
                time.sleep(2.0 * (2 ** attempt))
                continue
            raise


def run_gemini_agent(
    api_key: str,
    model: str,
    arm: str,
    system_prompt: str,
    user_prompt: str,
    tools_runner: LocalRepoTools,
    include_orca_telemetry: bool = False,
    max_turns: int = 12,
) -> dict:
    t0 = time.perf_counter()
    decls = build_gemini_tool_decls(arm, include_orca_telemetry)
    contents = [{"role": "user", "parts": [{"text": user_prompt}]}]
    steps = []
    totals = {
        "prompt_tokens": 0,
        "output_tokens": 0,
        "cached_tokens": 0,
        "thought_tokens": 0,
        "total_tokens": 0,
        "turns": 0,
        "tool_calls": 0,
        "treedb_tool_calls": 0,
        "memory_tool_calls": 0,
    }
    tool_counts = defaultdict(int)
    final_text = ""

    for turn in range(1, max_turns + 1):
        payload = {
            "systemInstruction": {"parts": [{"text": system_prompt}]},
            "contents": contents,
            "tools": [{"functionDeclarations": decls}],
            "generationConfig": {"temperature": 0.0, "maxOutputTokens": 2048},
        }
        resp = call_gemini_api(api_key, model, payload)
        usage = resp.get("usageMetadata", {})
        totals["turns"] += 1
        totals["prompt_tokens"] += int(usage.get("promptTokenCount", 0))
        totals["output_tokens"] += int(usage.get("candidatesTokenCount", 0))
        totals["cached_tokens"] += int(usage.get("cachedContentTokenCount", 0))
        totals["thought_tokens"] += int(usage.get("thoughtsTokenCount", 0))
        totals["total_tokens"] += int(usage.get("totalTokenCount", 0))

        cands = resp.get("candidates", [])
        if not cands:
            steps.append({"turn": turn, "error": "no candidates", "usage": usage})
            break
        content = cands[0].get("content", {})
        parts = content.get("parts", [])
        contents.append({"role": "model", "parts": parts})

        fn_calls = [p["functionCall"] for p in parts if "functionCall" in p]
        texts = [p.get("text", "") for p in parts if "text" in p and not p.get("thought")]
        if texts:
            final_text = "\n".join(texts).strip()

        if not fn_calls:
            steps.append({"turn": turn, "assistant_text": final_text[:1000], "usage": usage})
            break

        resp_parts = []
        step_calls = []
        for fc in fn_calls:
            fname = fc["name"]
            fargs = fc.get("args", {}) or {}
            out = tools_runner.dispatch(fname, fargs)
            totals["tool_calls"] += 1
            tool_counts[fname] += 1
            if fname.startswith("treedb_"):
                totals["treedb_tool_calls"] += 1
            if "memory_" in fname:
                totals["memory_tool_calls"] += 1
            step_calls.append({"name": fname, "args": fargs, "result_bytes": len(out.encode("utf-8", "ignore"))})
            resp_parts.append({"functionResponse": {"name": fname, "response": {"output": out}}})
        contents.append({"role": "user", "parts": resp_parts})
        steps.append({"turn": turn, "tool_calls": step_calls, "usage": usage})

    # If turn budget was exhausted while still calling tools, force one final text-only synthesis turn.
    if not final_text:
        contents.append({
            "role": "user",
            "parts": [{"text": "Tool turn budget reached. Provide your concise final answer now with the exact root cause / file paths / symbols found."}],
        })
        payload = {
            "systemInstruction": {"parts": [{"text": system_prompt}]},
            "contents": contents,
            "generationConfig": {"temperature": 0.0, "maxOutputTokens": 2048},
        }
        resp = call_gemini_api(api_key, model, payload)
        usage = resp.get("usageMetadata", {})
        totals["turns"] += 1
        totals["prompt_tokens"] += int(usage.get("promptTokenCount", 0))
        totals["output_tokens"] += int(usage.get("candidatesTokenCount", 0))
        totals["cached_tokens"] += int(usage.get("cachedContentTokenCount", 0))
        totals["thought_tokens"] += int(usage.get("thoughtsTokenCount", 0))
        totals["total_tokens"] += int(usage.get("totalTokenCount", 0))
        cands = resp.get("candidates", [])
        if cands:
            parts = cands[0].get("content", {}).get("parts", [])
            texts = [p.get("text", "") for p in parts if "text" in p and not p.get("thought")]
            final_text = "\n".join(texts).strip()
        steps.append({"turn": totals["turns"], "forced_final": True, "assistant_text": final_text[:1000], "usage": usage})

    elapsed_s = round(time.perf_counter() - t0, 3)
    totals["wall_s"] = elapsed_s
    totals["tool_counts"] = dict(tool_counts)
    return {
        "schema_version": "ATIF-v1.6",
        "model": model,
        "arm": arm,
        "final_text": final_text,
        "metrics": totals,
        "steps": steps,
    }


def run_gemini_scoped_handoff_agent(
    api_key: str,
    model: str,
    role_prompt: str,
    user_prompt: str,
    tools_runner: LocalRepoTools,
    include_orca_telemetry: bool = False,
    phase1_turns: int = 6,
    phase2_turns: int = 6,
) -> dict:
    """Two-phase incident/issue-scoped working-memory handoff (Scout -> Fresh-Context Resolver).
    Strictly isolated via `tools_runner.memory_namespace` & `tools_runner.memory_branch` (zero cross-task leakage).
    """
    t0 = time.perf_counter()
    scout_sys = (
        f"{role_prompt}\n\n{SKILL_SEARCH_PROMPT}\n\n"
        "## Phase 1: Triage Scout (Incident-Scoped Working Memory)\n"
        "You have up to 6 turns to gather key anomalous telemetry and locate the suspect service, file path(s), and symbol(s).\n"
        "When you have strong evidence (or before turn 6 ends), call `treedb_memory_handoff(summary=..., linked_paths=[...], next_steps=[...])` "
        "to hand off ONLY verified facts, file paths, and next verification steps to a fresh-context Phase 2 Resolver."
    )
    p1 = run_gemini_agent(
        api_key=api_key,
        model=model,
        arm="arm5_scoped",
        system_prompt=scout_sys,
        user_prompt=user_prompt,
        tools_runner=tools_runner,
        include_orca_telemetry=include_orca_telemetry,
        max_turns=phase1_turns,
    )
    # Ensure a scoped handoff is persisted in TreeDB even if Phase 1 didn't explicitly invoke memory_handoff
    if p1["metrics"]["tool_counts"].get("treedb_memory_handoff", 0) == 0:
        tools_runner.dispatch(
            "treedb_memory_handoff",
            {
                "summary": (p1["final_text"] or "Phase 1 triage complete; verify suspect files and fault mechanism.")[:1500],
                "next_steps": ["Verify exact file path, symbol, and root-cause mechanism using TreeDB tools."],
            },
        )
        p1["metrics"]["tool_calls"] += 1
        p1["metrics"]["treedb_tool_calls"] += 1
        p1["metrics"]["memory_tool_calls"] += 1
        p1["metrics"]["tool_counts"]["treedb_memory_handoff"] = 1

    # Phase 2: Fresh context window (drops all Phase 1 raw multi-KB tool dumps!)
    # Pull compact incident-scoped memory_pack (~600 tokens) directly from TreeDB
    pack_text = tools_runner.dispatch("treedb_memory_pack", {"query": user_prompt[:200], "max_tokens": 600})
    resolver_sys = (
        f"{role_prompt}\n\n{SKILL_SEARCH_PROMPT}\n\n"
        "## Phase 2: Fresh-Context Resolver (Post-Compaction Scoped Handoff)\n"
        "You are starting from a clean context window with ONLY the compact incident-scoped TreeDB `memory_pack` below.\n"
        "Verify the candidate file path(s) and exact symbol/feature-flag directly with `treedb_find_symbol` / `treedb_get_file_context` "
        "and provide your concise, verified final answer immediately."
    )
    resolver_user = (
        f"{user_prompt}\n\n"
        f"### Scoped TreeDB Handoff (`memory_pack` for `{tools_runner.memory_namespace}`):\n"
        f"{pack_text[:3000]}\n\n"
        "Verify the exact code location and provide your final answer."
    )
    p2 = run_gemini_agent(
        api_key=api_key,
        model=model,
        arm="arm4",  # Phase 2 only needs search/code tools (already received scoped memory_pack)
        system_prompt=resolver_sys,
        user_prompt=resolver_user,
        tools_runner=tools_runner,
        include_orca_telemetry=include_orca_telemetry,
        max_turns=phase2_turns,
    )

    # Combine exact API metrics from Phase 1 + Phase 2
    combined_counts = defaultdict(int, p1["metrics"]["tool_counts"])
    combined_counts["treedb_memory_pack"] += 1
    for k, v in p2["metrics"]["tool_counts"].items():
        combined_counts[k] += v
    totals = {
        "prompt_tokens": p1["metrics"]["prompt_tokens"] + p2["metrics"]["prompt_tokens"],
        "output_tokens": p1["metrics"]["output_tokens"] + p2["metrics"]["output_tokens"],
        "cached_tokens": p1["metrics"]["cached_tokens"] + p2["metrics"]["cached_tokens"],
        "thought_tokens": p1["metrics"]["thought_tokens"] + p2["metrics"]["thought_tokens"],
        "total_tokens": p1["metrics"]["total_tokens"] + p2["metrics"]["total_tokens"],
        "turns": p1["metrics"]["turns"] + p2["metrics"]["turns"],
        "tool_calls": p1["metrics"]["tool_calls"] + p2["metrics"]["tool_calls"] + 1,
        "treedb_tool_calls": p1["metrics"]["treedb_tool_calls"] + p2["metrics"]["treedb_tool_calls"] + 1,
        "memory_tool_calls": p1["metrics"]["memory_tool_calls"] + p2["metrics"]["memory_tool_calls"] + 1,
        "phase1_tokens": p1["metrics"]["total_tokens"],
        "phase2_tokens": p2["metrics"]["total_tokens"],
        "wall_s": round(time.perf_counter() - t0, 3),
        "tool_counts": dict(combined_counts),
    }
    return {
        "schema_version": "ATIF-v1.6",
        "model": model,
        "arm": "arm5_scoped",
        "final_text": p2["final_text"] or p1["final_text"],
        "metrics": totals,
        "steps": [{"phase": 1, "steps": p1["steps"]}, {"phase": 2, "memory_pack_bytes": len(pack_text), "steps": p2["steps"]}],
    }


def hydrate_from_trajectories(suite_name: str, arms: list, out_trials: dict, traj_root: Path):
    for arm in arms:
        arm_dir = traj_root / suite_name / arm
        if not arm_dir.exists():
            continue
        out_trials.setdefault(arm, {})
        for p in arm_dir.glob("*.json"):
            tid = p.stem
            if tid in out_trials[arm]:
                continue
            try:
                d = json.loads(p.read_text(encoding="utf-8"))
                rec = {
                    "task_id": d.get("task_id", tid),
                    "metrics": d["metrics"],
                    "grade": d["grade"],
                }
                if "difficulty" in d:
                    rec["difficulty"] = d["difficulty"]
                if "repo" in d:
                    rec["repo"] = d["repo"]
                out_trials[arm][tid] = rec
            except Exception:
                pass


def grade_orca(task: dict, final_text: str, repo_dir: Path) -> dict:
    gt = task["ground_truth"]
    ff = gt["feature_flag"]
    gold_files = gt["gold_files"]
    low = final_text.lower()
    rca_exact = ff.lower() in low

    # Check exact file path or basename match from gold_files
    file_hits = []
    for gf in gold_files:
        if gf.lower() in low or Path(gf).name.lower() in low:
            file_hits.append(gf)
    file_loc = len(file_hits) > 0

    # Hallucination check: any cited `src/...` path that does not exist in repo
    cited_src = set(re.findall(r"(src/[A-Za-z0-9_./-]+\.[A-Za-z0-9]+)", final_text))
    hallucinated = [p for p in cited_src if not (repo_dir / p).exists()]
    return {
        "rca_exact": rca_exact,
        "file_localization": file_loc,
        "matched_gold_files": file_hits,
        "hallucinated_paths": hallucinated,
        "hallucination": len(hallucinated) > 0,
    }


def grade_swebench(task: dict, final_text: str) -> dict:
    gold_files = task["gold_files"]
    low = final_text.lower()
    matched = [gf for gf in gold_files if gf.lower() in low or Path(gf).name.lower() in low]
    gold_file_recall = len(matched) / max(len(gold_files), 1)
    # Check if agent extracted symbols/functions touched in gold_patch
    hunk_syms = set(re.findall(r"@@ .* @@\s+(?:def|class)\s+([A-Za-z0-9_]+)", task.get("gold_patch", "")))
    sym_hits = [s for s in hunk_syms if s.lower() in low]
    sym_recall = (len(sym_hits) / len(hunk_syms)) if hunk_syms else (1.0 if matched else 0.0)
    return {
        "gold_file_hit": len(matched) > 0,
        "gold_file_recall": round(gold_file_recall, 3),
        "matched_gold_files": matched,
        "hunk_symbol_recall": round(sym_recall, 3),
        "matched_hunk_symbols": sym_hits,
    }


def grade_multiframework(task: dict, final_text: str) -> dict:
    low = final_text.lower()
    ef = task.get("expected_files", [])
    es = task.get("expected_symbols", [])
    f_hits = [f for f in ef if f.lower() in low or Path(f).name.lower() in low]
    s_hits = [s for s in es if s.lower() in low]
    f_rec = len(f_hits) / max(len(ef), 1)
    s_rec = len(s_hits) / max(len(es), 1)
    return {
        "file_recall": round(f_rec, 3),
        "symbol_recall": round(s_rec, 3),
        "pass": (f_rec >= 0.5 and s_rec >= 0.5),
        "matched_files": f_hits,
        "matched_symbols": s_hits,
    }


def build_system_prompt(arm: str, role_prompt: str) -> str:
    parts = [role_prompt]
    if arm in ("arm4", "arm5"):
        parts.append(SKILL_SEARCH_PROMPT)
    if arm == "arm5":
        parts.append(SKILL_MEMORY_PROMPT)
    return "\n\n".join(parts)


def run_orca_suite(args, api_key: str, existing_trials: dict, traj_root: Path) -> dict:
    manifest = json.loads((HERE / "orca_n24_manifest.json").read_text(encoding="utf-8"))
    tasks = manifest["tasks"][: args.limit] if args.limit else manifest["tasks"]
    repo_dir = Path(args.otel_repo).resolve()
    data_base = Path(args.work_dir) / "treedb_orca"

    role_prompt = (
        "You are an expert SRE and software engineer investigating a production incident in OpenTelemetry Demo (`opentelemetry-demo`).\n"
        "Use the telemetry tools (`query_anomalous_metrics`, `query_error_logs`, `list_services`) and repository code tools to:\n"
        "1. Identify the exact root-cause feature flag or fault mechanism.\n"
        "2. Localize the exact source file(s) and function(s) in `src/...` implementing the fault.\n"
        "Return a concise final answer naming the exact feature flag (e.g. `adHighCpu`), exact `src/...` file path(s), and root-cause explanation."
    )

    out_trials = copy.deepcopy(existing_trials)
    if args.resume:
        hydrate_from_trajectories("orca", args.arms, out_trials, traj_root)
    for arm in args.arms:
        out_trials.setdefault(arm, {})
        treedb_srv = None
        if arm in ("arm2", "arm4", "arm5", "arm5_scoped"):
            if arm in ("arm5", "arm5_scoped"):
                d_arm5 = data_base / f"{arm}_mem_store"
                if not args.resume and d_arm5.exists():
                    shutil.rmtree(d_arm5)
                treedb_srv = TreeDBMCPServer(args.treedb_bin, repo_dir, d_arm5)
            else:
                treedb_srv = TreeDBMCPServer(args.treedb_bin, repo_dir, data_base / "base_index")
            treedb_srv.start()

        try:
            pending = [t for t in tasks if not (args.resume and t["task_id"] in out_trials[arm])]
            print(f"[ORCA][{arm}] running {len(pending)}/{len(tasks)} tasks (skipped {len(tasks)-len(pending)} cached)...", flush=True)

            def exec_one(task):
                user_prompt = (
                    f"Incident report ({task['reported_styled']}):\n"
                    f"{task['user_facing_issue']}\n\n"
                    f"Investigate the telemetry and codebase, then provide the exact root-cause feature flag and exact source file path(s)."
                )
                ns = f"incident:{task['task_id']}" if arm == "arm5_scoped" else ""
                br = f"incident/{task['task_id']}" if arm == "arm5_scoped" else ""
                runner = LocalRepoTools(
                    repo_dir,
                    treedb=treedb_srv,
                    orca_telemetry=task["sanitized_telemetry"],
                    memory_namespace=ns,
                    memory_branch=br,
                )
                if arm == "arm5_scoped":
                    res = run_gemini_scoped_handoff_agent(
                        api_key=api_key,
                        model=args.model,
                        role_prompt=role_prompt,
                        user_prompt=user_prompt,
                        tools_runner=runner,
                        include_orca_telemetry=True,
                        phase1_turns=6,
                        phase2_turns=6,
                    )
                else:
                    res = run_gemini_agent(
                        api_key=api_key,
                        model=args.model,
                        arm=arm,
                        system_prompt=build_system_prompt(arm, role_prompt),
                        user_prompt=user_prompt,
                        tools_runner=runner,
                        include_orca_telemetry=True,
                        max_turns=12,
                    )
                grade = grade_orca(task, res["final_text"], repo_dir)
                res["grade"] = grade
                res["task_id"] = task["task_id"]
                res["difficulty"] = task["difficulty"]
                # Write ATIF trajectory
                tpath = traj_root / "orca" / arm / f"{task['task_id']}.json"
                tpath.parent.mkdir(parents=True, exist_ok=True)
                tpath.write_text(json.dumps(res, indent=2) + "\n", encoding="utf-8")
                return {
                    "task_id": task["task_id"],
                    "difficulty": task["difficulty"],
                    "feature_flag": task["ground_truth"]["feature_flag"],
                    "metrics": res["metrics"],
                    "grade": grade,
                }

            if arm == "arm5" or args.concurrency <= 1:
                for idx, t in enumerate(pending, 1):
                    r = exec_one(t)
                    out_trials[arm][t["task_id"]] = r
                    print(
                        f"  [ORCA][{arm}] {idx}/{len(pending)} {t['difficulty']:6s} rca={r['grade']['rca_exact']} "
                        f"file={r['grade']['file_localization']} tok={r['metrics']['total_tokens']} turns={r['metrics']['turns']}",
                        flush=True,
                    )
            else:
                with concurrent.futures.ThreadPoolExecutor(max_workers=args.concurrency) as ex:
                    futs = {ex.submit(exec_one, t): t for t in pending}
                    done = 0
                    for fut in concurrent.futures.as_completed(futs):
                        r = fut.result()
                        done += 1
                        out_trials[arm][r["task_id"]] = r
                        print(
                            f"  [ORCA][{arm}] {done}/{len(pending)} {r['difficulty']:6s} rca={r['grade']['rca_exact']} "
                            f"file={r['grade']['file_localization']} tok={r['metrics']['total_tokens']} turns={r['metrics']['turns']}",
                            flush=True,
                        )
        finally:
            if treedb_srv:
                treedb_srv.stop()

    return out_trials


def ensure_swe_repo(repo: str, commits: list, cache_root: Path) -> Path:
    slug = repo.replace("/", "__")
    dst = cache_root / slug
    if not (dst / ".git").exists():
        dst.parent.mkdir(parents=True, exist_ok=True)
        subprocess.run(["git", "clone", "--quiet", "--filter=blob:none", f"https://github.com/{repo}.git", str(dst)], check=True)
    for sha in commits:
        chk = subprocess.run(["git", "-C", str(dst), "cat-file", "-e", f"{sha}^{{commit}}"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        if chk.returncode != 0:
            subprocess.run(["git", "-C", str(dst), "fetch", "--quiet", "--depth", "1", "origin", sha], check=True)
    return dst


def run_swebench_suite(args, api_key: str, existing_trials: dict, traj_root: Path) -> dict:
    manifest = json.loads((HERE / "swebench_n20_manifest.json").read_text(encoding="utf-8"))
    tasks = manifest["tasks"][: args.limit] if args.limit else manifest["tasks"]
    by_repo = defaultdict(list)
    for t in tasks:
        by_repo[t["repo"]].append(t)

    role_prompt = (
        "You are an expert software engineer localizing and diagnosing a real GitHub issue from SWE-bench Verified.\n"
        "Use the repository search/code tools to locate the exact file(s) and function(s)/class(es) that must be modified to fix the issue, "
        "and propose a concise fix plan with exact file paths and symbol names."
    )

    out_trials = copy.deepcopy(existing_trials)
    if args.resume:
        hydrate_from_trajectories("swebench", args.arms, out_trials, traj_root)
    repo_cache = Path(args.work_dir) / "swe_repos"
    data_base = Path(args.work_dir) / "treedb_swe"

    for repo, rtasks in by_repo.items():
        slug = repo.replace("/", "__")
        repo_dir = ensure_swe_repo(repo, [t["base_commit"] for t in rtasks], repo_cache)
        base_idx = data_base / slug / "base_index"
        for arm in args.arms:
            out_trials.setdefault(arm, {})
            pending = [t for t in rtasks if not (args.resume and t["instance_id"] in out_trials[arm])]
            if not pending:
                print(f"[SWE][{repo}][{arm}] all {len(rtasks)} issues cached.", flush=True)
                continue
            treedb_srv = None
            if arm in ("arm2", "arm4", "arm5", "arm5_scoped"):
                if arm in ("arm5", "arm5_scoped"):
                    d_arm5 = data_base / slug / f"{arm}_mem_store"
                    if not args.resume and d_arm5.exists():
                        shutil.rmtree(d_arm5)
                    treedb_srv = TreeDBMCPServer(args.treedb_bin, repo_dir, d_arm5)
                else:
                    treedb_srv = TreeDBMCPServer(args.treedb_bin, repo_dir, base_idx)
                treedb_srv.start()

            try:
                print(f"[SWE][{repo}][{arm}] running {len(pending)}/{len(rtasks)} issues (concurrency={1 if arm == 'arm5' else args.concurrency})...", flush=True)

                def exec_swe(t):
                    user_prompt = (
                        f"Repository: {repo}\nIssue ID: {t['instance_id']}\n\n"
                        f"Problem Statement:\n{t['problem_statement'][:4000]}\n\n"
                        f"Locate the exact source file(s) and function/class symbol(s) responsible and explain the minimal fix."
                    )
                    ns = f"issue:{t['instance_id']}" if arm == "arm5_scoped" else ""
                    br = f"issue/{t['instance_id']}" if arm == "arm5_scoped" else ""
                    runner = LocalRepoTools(
                        repo_dir,
                        treedb=treedb_srv,
                        git_ref=t["base_commit"],
                        memory_namespace=ns,
                        memory_branch=br,
                    )
                    if arm == "arm5_scoped":
                        res = run_gemini_scoped_handoff_agent(
                            api_key=api_key,
                            model=args.model,
                            role_prompt=role_prompt,
                            user_prompt=user_prompt,
                            tools_runner=runner,
                            include_orca_telemetry=False,
                            phase1_turns=6,
                            phase2_turns=6,
                        )
                    else:
                        res = run_gemini_agent(
                            api_key=api_key,
                            model=args.model,
                            arm=arm,
                            system_prompt=build_system_prompt(arm, role_prompt),
                            user_prompt=user_prompt,
                            tools_runner=runner,
                            include_orca_telemetry=False,
                            max_turns=12,
                        )
                    grade = grade_swebench(t, res["final_text"])
                    res["grade"] = grade
                    res["task_id"] = t["instance_id"]
                    res["repo"] = repo
                    tpath = traj_root / "swebench" / arm / f"{t['instance_id']}.json"
                    tpath.parent.mkdir(parents=True, exist_ok=True)
                    tpath.write_text(json.dumps(res, indent=2) + "\n", encoding="utf-8")
                    return {
                        "task_id": t["instance_id"],
                        "repo": repo,
                        "metrics": res["metrics"],
                        "grade": grade,
                    }

                if arm == "arm5" or args.concurrency <= 1:
                    for idx, t in enumerate(pending, 1):
                        rec = exec_swe(t)
                        out_trials[arm][rec["task_id"]] = rec
                        print(
                            f"  [SWE][{repo}][{arm}] {idx}/{len(pending)} file_hit={rec['grade']['gold_file_hit']} "
                            f"sym_rec={rec['grade']['hunk_symbol_recall']} tok={rec['metrics']['total_tokens']} turns={rec['metrics']['turns']}",
                            flush=True,
                        )
                else:
                    with concurrent.futures.ThreadPoolExecutor(max_workers=args.concurrency) as ex:
                        futs = {ex.submit(exec_swe, t): t for t in pending}
                        done = 0
                        for fut in concurrent.futures.as_completed(futs):
                            rec = fut.result()
                            done += 1
                            out_trials[arm][rec["task_id"]] = rec
                            print(
                                f"  [SWE][{repo}][{arm}] {done}/{len(pending)} file_hit={rec['grade']['gold_file_hit']} "
                                f"sym_rec={rec['grade']['hunk_symbol_recall']} tok={rec['metrics']['total_tokens']} turns={rec['metrics']['turns']}",
                                flush=True,
                            )
            finally:
                if treedb_srv:
                    treedb_srv.stop()

    return out_trials


def run_claude_cli_task(repo_dir: Path, prompt: str, arm: str, mcp_url: str = "") -> dict:
    t0 = time.perf_counter()
    cmd = ["claude", "-p", prompt, "--output-format", "json", "--permission-mode", "bypassPermissions", "--max-turns", "10"]
    tmp_cfg = None
    try:
        if arm in ("arm2", "arm4") and mcp_url:
            tmp_cfg = tempfile.NamedTemporaryFile(mode="w", suffix=".json", delete=False)
            json.dump({"mcpServers": {"treedb": {"type": "http", "url": mcp_url}}}, tmp_cfg)
            tmp_cfg.close()
            cmd += ["--mcp-config", tmp_cfg.name, "--strict-mcp-config"]
        else:
            tmp_cfg = tempfile.NamedTemporaryFile(mode="w", suffix=".json", delete=False)
            json.dump({"mcpServers": {}}, tmp_cfg)
            tmp_cfg.close()
            cmd += ["--mcp-config", tmp_cfg.name, "--strict-mcp-config"]
        if arm == "arm4":
            cmd += ["--append-system-prompt", SKILL_SEARCH_PROMPT]
        p = subprocess.run(cmd, cwd=str(repo_dir), stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, timeout=180)
        elapsed_s = round(time.perf_counter() - t0, 3)
        data = json.loads(p.stdout) if p.stdout.strip().startswith("{") else {}
        usage = data.get("usage", {})
        in_tok = int(usage.get("input_tokens", 0))
        cache_read = int(usage.get("cache_read_input_tokens", 0))
        cache_create = int(usage.get("cache_creation_input_tokens", 0))
        out_tok = int(usage.get("output_tokens", 0))
        return {
            "ok": p.returncode == 0 and not data.get("is_error", False),
            "final_text": data.get("result", ""),
            "metrics": {
                "input_tokens": in_tok,
                "cache_read_tokens": cache_read,
                "cache_create_tokens": cache_create,
                "output_tokens": out_tok,
                "total_tokens": in_tok + cache_read + cache_create + out_tok,
                "cost_usd": data.get("total_cost_usd"),
                "turns": data.get("num_turns"),
                "wall_s": elapsed_s,
            },
            "error": p.stderr[-300:] if p.returncode != 0 else "",
        }
    finally:
        if tmp_cfg and os.path.exists(tmp_cfg.name):
            os.unlink(tmp_cfg.name)


def run_codex_cli_task(repo_dir: Path, prompt: str, arm: str, mcp_url: str = "") -> dict:
    t0 = time.perf_counter()
    full_prompt = (SKILL_SEARCH_PROMPT + "\n\n" + prompt) if arm == "arm4" else prompt
    cmd = ["codex", "exec", "--json", "--sandbox", "read-only", "--skip-git-repo-check"]
    if arm in ("arm2", "arm4") and mcp_url:
        cmd += ["-c", f'mcp_servers.treedb.url="{mcp_url}"']
    cmd.append(full_prompt)
    p = subprocess.run(cmd, cwd=str(repo_dir), stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, timeout=180)
    elapsed_s = round(time.perf_counter() - t0, 3)
    in_tok = cached_tok = out_tok = turns = 0
    final_text = ""
    for line in p.stdout.splitlines():
        line = line.strip()
        if not line.startswith("{"):
            continue
        try:
            ev = json.loads(line)
        except Exception:
            continue
        if ev.get("type") == "turn.completed":
            turns += 1
            u = ev.get("usage", {})
            in_tok += int(u.get("input_tokens", 0))
            cached_tok += int(u.get("cached_input_tokens", 0))
            out_tok += int(u.get("output_tokens", 0))
        elif ev.get("type") == "item.completed":
            item = ev.get("item", {})
            if item.get("type") == "agent_message" and item.get("text"):
                final_text = item["text"]
    return {
        "ok": p.returncode == 0 and bool(final_text),
        "final_text": final_text,
        "metrics": {
            "input_tokens": in_tok,
            "cached_tokens": cached_tok,
            "output_tokens": out_tok,
            "total_tokens": in_tok + out_tok,
            "turns": turns,
            "wall_s": elapsed_s,
        },
        "error": p.stderr[-300:] if p.returncode != 0 else "",
    }


def run_token_diet_v2_suite(args, api_key: str, existing_trials: dict, traj_root: Path) -> dict:
    manifest = json.loads((HERE / "tasks_multiframework.json").read_text(encoding="utf-8"))
    tasks = manifest["tasks"][: args.limit] if args.limit else manifest["tasks"]
    repo_map = {
        "snissn/gomap": Path(args.gomap_repo).resolve(),
        "open-telemetry/opentelemetry-demo": Path(args.otel_repo).resolve(),
    }
    frameworks = [f.strip() for f in args.frameworks.split(",") if f.strip()]
    mf_arms = [a for a in args.arms if a in ("arm0", "arm2", "arm4", "arm5_scoped")]
    out_trials = copy.deepcopy(existing_trials)

    # Start one local TreeDB daemon per repo
    daemons = {}
    data_base = Path(args.work_dir) / "treedb_mf"
    try:
        for rname, rpath in repo_map.items():
            if any(t["repo"] == rname for t in tasks):
                srv = TreeDBMCPServer(args.treedb_bin, rpath, data_base / rname.replace("/", "__"))
                srv.start()
                daemons[rname] = srv

        role_prompt = "You are a senior software engineer analyzing a real codebase. Answer accurately and concisely with exact file paths and symbol names."
        for fw in frameworks:
            out_trials.setdefault(fw, {})
            for arm in mf_arms:
                if fw != "gemini" and arm == "arm5_scoped":
                    continue
                out_trials[fw].setdefault(arm, {})
                for idx, t in enumerate(tasks, 1):
                    tid = t["task_id"]
                    if args.resume and tid in out_trials[fw][arm]:
                        continue
                    rpath = repo_map[t["repo"]]
                    srv = daemons.get(t["repo"])
                    print(f"[TokenDietV2][{fw}][{arm}] {idx}/{len(tasks)} {tid} ...", flush=True)
                    if fw == "gemini":
                        ns = f"task:{tid}" if arm == "arm5_scoped" else ""
                        br = f"task/{tid}" if arm == "arm5_scoped" else ""
                        runner = LocalRepoTools(rpath, treedb=srv if arm != "arm0" else None, memory_namespace=ns, memory_branch=br)
                        if arm == "arm5_scoped":
                            res = run_gemini_scoped_handoff_agent(
                                api_key=api_key,
                                model=args.model,
                                role_prompt=role_prompt,
                                user_prompt=t["prompt"],
                                tools_runner=runner,
                                include_orca_telemetry=False,
                                phase1_turns=5,
                                phase2_turns=5,
                            )
                        else:
                            res = run_gemini_agent(
                                api_key=api_key,
                                model=args.model,
                                arm=arm,
                                system_prompt=build_system_prompt(arm, role_prompt),
                                user_prompt=t["prompt"],
                                tools_runner=runner,
                                max_turns=10,
                            )
                        grade = grade_multiframework(t, res["final_text"])
                        rec = {"task_id": tid, "repo": t["repo"], "ok": True, "metrics": res["metrics"], "grade": grade}
                    elif fw == "claude":
                        res = run_claude_cli_task(rpath, t["prompt"], arm, mcp_url=srv.url if srv else "")
                        grade = grade_multiframework(t, res["final_text"])
                        rec = {"task_id": tid, "repo": t["repo"], "ok": res["ok"], "metrics": res["metrics"], "grade": grade, "error": res.get("error", "")}
                    elif fw == "codex":
                        res = run_codex_cli_task(rpath, t["prompt"], arm, mcp_url=srv.url if srv else "")
                        grade = grade_multiframework(t, res["final_text"])
                        rec = {"task_id": tid, "repo": t["repo"], "ok": res["ok"], "metrics": res["metrics"], "grade": grade, "error": res.get("error", "")}
                    else:
                        raise ValueError(f"Unknown framework: {fw}")
                    out_trials[fw][arm][tid] = rec
                    print(
                        f"  -> pass={grade['pass']} f_rec={grade['file_recall']} s_rec={grade['symbol_recall']} "
                        f"tok={rec['metrics'].get('total_tokens')} turns={rec['metrics'].get('turns')} wall={rec['metrics'].get('wall_s')}s",
                        flush=True,
                    )
    finally:
        for srv in daemons.values():
            srv.stop()

    return out_trials


def summarize_orca(trials: dict) -> dict:
    summary = {}
    for arm, tmap in trials.items():
        vals = list(tmap.values())
        if not vals:
            continue
        n = len(vals)
        summary[arm] = {
            "n": n,
            "rca_accuracy_pct": round(100.0 * sum(1 for v in vals if v["grade"]["rca_exact"]) / n, 1),
            "file_localization_pct": round(100.0 * sum(1 for v in vals if v["grade"]["file_localization"]) / n, 1),
            "hallucination_rate_pct": round(100.0 * sum(1 for v in vals if v["grade"]["hallucination"]) / n, 1),
            "mean_total_tokens": round(sum(v["metrics"]["total_tokens"] for v in vals) / n, 1),
            "mean_prompt_tokens": round(sum(v["metrics"]["prompt_tokens"] for v in vals) / n, 1),
            "mean_turns": round(sum(v["metrics"]["turns"] for v in vals) / n, 2),
            "mean_wall_s": round(sum(v["metrics"]["wall_s"] for v in vals) / n, 2),
            "by_difficulty": {
                d: {
                    "n": len([v for v in vals if v["difficulty"] == d]),
                    "rca_accuracy_pct": round(
                        100.0 * sum(1 for v in vals if v["difficulty"] == d and v["grade"]["rca_exact"]) / max(len([v for v in vals if v["difficulty"] == d]), 1),
                        1,
                    ),
                    "mean_total_tokens": round(
                        sum(v["metrics"]["total_tokens"] for v in vals if v["difficulty"] == d) / max(len([v for v in vals if v["difficulty"] == d]), 1),
                        1,
                    ),
                }
                for d in ("easy", "medium", "hard")
            },
        }
    return summary


def summarize_swebench(trials: dict) -> dict:
    summary = {}
    for arm, tmap in trials.items():
        vals = list(tmap.values())
        if not vals:
            continue
        n = len(vals)
        summary[arm] = {
            "n": n,
            "gold_file_hit_pct": round(100.0 * sum(1 for v in vals if v["grade"]["gold_file_hit"]) / n, 1),
            "mean_gold_file_recall": round(sum(v["grade"]["gold_file_recall"] for v in vals) / n, 3),
            "mean_hunk_symbol_recall": round(sum(v["grade"]["hunk_symbol_recall"] for v in vals) / n, 3),
            "mean_total_tokens": round(sum(v["metrics"]["total_tokens"] for v in vals) / n, 1),
            "mean_turns": round(sum(v["metrics"]["turns"] for v in vals) / n, 2),
            "mean_wall_s": round(sum(v["metrics"]["wall_s"] for v in vals) / n, 2),
        }
    return summary


def summarize_token_diet_v2(trials: dict) -> dict:
    summary = {}
    for fw, arms in trials.items():
        summary[fw] = {}
        for arm, tmap in arms.items():
            vals = [v for v in tmap.values() if v.get("ok", True)]
            if not vals:
                continue
            n = len(vals)
            summary[fw][arm] = {
                "n": n,
                "pass_rate_pct": round(100.0 * sum(1 for v in vals if v["grade"]["pass"]) / n, 1),
                "mean_file_recall": round(sum(v["grade"]["file_recall"] for v in vals) / n, 3),
                "mean_symbol_recall": round(sum(v["grade"]["symbol_recall"] for v in vals) / n, 3),
                "mean_total_tokens": round(sum(v["metrics"].get("total_tokens", 0) for v in vals) / n, 1),
                "mean_turns": round(sum((v["metrics"].get("turns") or 0) for v in vals) / n, 2),
                "mean_wall_s": round(sum((v["metrics"].get("wall_s") or 0) for v in vals) / n, 2),
            }
    return summary


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--suites", default="orca,swebench,token_diet_v2")
    ap.add_argument("--arms", default="arm0,arm2,arm4,arm5")
    ap.add_argument("--frameworks", default="gemini,claude,codex", help="Frameworks for token_diet_v2")
    ap.add_argument("--model", default="gemini-3-flash-preview")
    ap.add_argument("--treedb-bin", default="/tmp/bench-bins/treedb-repo-mcp")
    ap.add_argument("--otel-repo", default="/tmp/orca-bench-src/opentelemetry-demo")
    ap.add_argument("--gomap-repo", default="/Users/michaelseiler/dev/snissn/gomap")
    ap.add_argument("--work-dir", default="/tmp/treedb_agent_evals_work")
    ap.add_argument("--out", default=str(HERE / "results.json"))
    ap.add_argument("--resume", action="store_true")
    ap.add_argument("--limit", type=int, default=0)
    ap.add_argument("--concurrency", type=int, default=4)
    args = ap.parse_args()
    args.arms = [a.strip() for a in args.arms.split(",") if a.strip()]
    suites = [s.strip() for s in args.suites.split(",") if s.strip()]

    api_key = os.environ.get("GEMINI_API_KEY", "")
    if ("orca" in suites or "swebench" in suites or "gemini" in args.frameworks) and not api_key:
        raise SystemExit("GEMINI_API_KEY is required.")

    out_path = Path(args.out)
    existing = json.loads(out_path.read_text(encoding="utf-8")) if (args.resume and out_path.exists()) else {}
    existing.setdefault("meta", {})
    existing["meta"].update({
        "model": args.model,
        "timestamp_utc": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "suites_run": sorted(set(existing["meta"].get("suites_run", []) + suites)),
    })
    existing.setdefault("suites", {})
    traj_root = Path(args.work_dir) / "trajectories"

    if "orca" in suites:
        prev = existing["suites"].get("orca", {}).get("trials", {})
        trials = run_orca_suite(args, api_key, prev, traj_root)
        existing["suites"]["orca"] = {"summary": summarize_orca(trials), "trials": trials}
        out_path.write_text(json.dumps(existing, indent=2) + "\n", encoding="utf-8")

    if "swebench" in suites:
        prev = existing["suites"].get("swebench", {}).get("trials", {})
        trials = run_swebench_suite(args, api_key, prev, traj_root)
        existing["suites"]["swebench"] = {"summary": summarize_swebench(trials), "trials": trials}
        out_path.write_text(json.dumps(existing, indent=2) + "\n", encoding="utf-8")

    if "token_diet_v2" in suites:
        prev = existing["suites"].get("token_diet_v2", {}).get("trials", {})
        trials = run_token_diet_v2_suite(args, api_key, prev, traj_root)
        existing["suites"]["token_diet_v2"] = {"summary": summarize_token_diet_v2(trials), "trials": trials}
        out_path.write_text(json.dumps(existing, indent=2) + "\n", encoding="utf-8")

    print(f"Wrote {out_path}", flush=True)


if __name__ == "__main__":
    main()
