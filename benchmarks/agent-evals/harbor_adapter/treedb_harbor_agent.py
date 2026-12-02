#!/usr/bin/env python3
"""
Drop-in Harbor Agent Adapter for TreeDB (`treedb-repo-mcp`) + Skills.

Usage with Harbor (`uvx harbor run`):
  1. Ensure `treedb-repo-mcp` is mounted or reachable inside the Harbor task container
     (either via HTTP MCP endpoint `TREEDB_MCP_URL` or local stdio binary).
  2. Configure `job-config.yaml` with one of the 4 experimental arms:
     - arm0: Vanilla agent (no TreeDB MCP, no skill)
     - arm2: Preloaded TreeDB MCP, no skill
     - arm4: Preloaded TreeDB MCP + treedb-repo-mcp-search & treedb-agent-memory skills
     - arm5: Sequential multi-task TreeDB MCP + skills + persistent agent_memories

This module generates the exact Harbor job-config overlay and MCP client config
for `claude-code`, `codex`, `gemini-cli`, and `pi` Harbor agents.
"""

import argparse
import json
from pathlib import Path

SKILL_SEARCH_CONCISE = (
    "You have access to a pre-indexed `treedb` MCP server for this repository. "
    "ALWAYS prefer `find_symbol(defs_only=true)` for definitions, `code_graph(mode='callers'|'blast_radius'|'call_path')` "
    "for call-graph traversal, `search_code(response_mode='passage')` for ranked code/doc retrieval, "
    "`phrase_search` for exact error strings/literals, and `get_file_context` for targeted line windows "
    "BEFORE running broad recursive grep or reading whole files."
)

SKILL_MEMORY_CONCISE = (
    "You also have persistent cross-task TreeDB Agentic Memory. "
    "At the start of a task, call `memory_pack` to recall verified architecture facts, service-to-code mappings, "
    "and prior incident/issue root causes. Verify recalled claims against current code. "
    "When you confirm a durable service/code mapping or root-cause invariant, call `memory_retain` with `linked_paths`."
)


def build_arm_config(arm: str, mcp_url: str, repo_name: str) -> dict:
    if arm == "arm0":
        return {"arm": arm, "mcp_servers": {}, "system_prompt_append": ""}
    mcp = {
        "treedb": {
            "transport": "streamable-http",
            "url": mcp_url,
            "default_repo": repo_name,
        }
    }
    if arm == "arm2":
        return {"arm": arm, "mcp_servers": mcp, "system_prompt_append": ""}
    if arm == "arm4":
        return {"arm": arm, "mcp_servers": mcp, "system_prompt_append": SKILL_SEARCH_CONCISE}
    if arm == "arm5":
        return {
            "arm": arm,
            "mcp_servers": mcp,
            "system_prompt_append": SKILL_SEARCH_CONCISE + "\n\n" + SKILL_MEMORY_CONCISE,
        }
    raise ValueError(f"Unknown arm: {arm}")


def main():
    ap = argparse.ArgumentParser(description="Emit Harbor MCP + Skill arm configuration for TreeDB")
    ap.add_argument("--arm", choices=["arm0", "arm2", "arm4", "arm5"], required=True)
    ap.add_argument("--mcp-url", default="http://host.docker.internal:7337/mcp")
    ap.add_argument("--repo", default="open-telemetry/opentelemetry-demo")
    ap.add_argument("--out", default="")
    args = ap.parse_args()

    cfg = build_arm_config(args.arm, args.mcp_url, args.repo)
    rendered = json.dumps(cfg, indent=2) + "\n"
    if args.out:
        Path(args.out).write_text(rendered, encoding="utf-8")
    else:
        print(rendered, end="")


if __name__ == "__main__":
    main()
