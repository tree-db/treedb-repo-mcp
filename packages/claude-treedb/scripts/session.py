#!/usr/bin/env python3
"""SessionStart and SubagentStart hook.

SessionStart records what the peer-message monitor needs, because monitors do
not receive plugin settings. Both events add short, factual context.
"""

import json
import os
import re
import sys
from pathlib import Path
from urllib.parse import urlsplit

DEFAULT_URL = "http://127.0.0.1:7337/mcp"


def agent_id_for(session_id):
    """The ID treedb-agent-hook.sh reports, so both update one dashboard row."""
    explicit = os.environ.get("TREEDB_AGENT_ID", "").strip()
    short = re.sub(r"[^a-zA-Z0-9]", "", session_id)[:8].lower()
    return explicit or f"claude-{short}"


def enabled(option):
    return os.environ.get(f"CLAUDE_PLUGIN_OPTION_{option}", "true") == "true"


def display_url(url):
    """The URL without credentials or query, safe to show the model."""
    parts = urlsplit(url)
    return f"{parts.scheme}://{parts.netloc.rpartition('@')[2]}{parts.path}"


def is_running(pid):
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except OSError:
        pass
    return True


def write_record(data_dir, pid, record):
    sessions = Path(data_dir) / "sessions"
    sessions.mkdir(mode=0o700, parents=True, exist_ok=True)
    for old in sessions.iterdir():
        owner = old.name.split(".")[0]
        if owner.isdigit() and not is_running(int(owner)):
            old.unlink(missing_ok=True)
    temp = sessions / f"{pid}.tmp"
    with open(os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600), "w", encoding="utf-8") as f:
        json.dump(record, f)
    temp.replace(sessions / f"{pid}.json")


def main():
    event = json.load(sys.stdin)
    session_id = str(event.get("session_id") or "")
    if not session_id:
        return
    url = os.environ.get("CLAUDE_PLUGIN_OPTION_SERVER_URL") or DEFAULT_URL
    agent_id = agent_id_for(session_id)
    tools = 'TreeDB tools are named mcp__plugin_treedb_treedb__* (or mcp__treedb__* if the server was already configured). When they are deferred, ToolSearch with the query "treedb" loads them.'
    if sys.argv[1] == "subagent":
        name = "SubagentStart"
        context = (
            f"{tools} The parent session's TreeDB session_id is {session_id}. "
            "The parent reports its own status, so subagents do not call register_turn."
        )
    else:
        name = "SessionStart"
        data_dir, pid = os.environ.get("CLAUDE_PLUGIN_DATA"), os.environ.get("CLAUDE_PID", "")
        if data_dir and pid.isdigit():
            write_record(data_dir, pid, {
                "session_id": session_id,
                "agent_id": agent_id,
                "url": url,
                # The server lists every listening session, so no presence means no stream.
                "peer_messages": enabled("PRESENCE") and enabled("PEER_MESSAGES"),
            })
        context = (
            f"The TreeDB plugin is configured for {display_url(url)}. {tools} "
            f"This session's TreeDB session_id is {session_id} and its agent_id is {agent_id}. "
            "Replies from peers and compute offers reach this session only when register_turn, "
            "agent_message and compute_lease were called with that session_id. "
            "The treedb skills describe search, memory and coordination."
        )
    print(json.dumps({"hookSpecificOutput": {"hookEventName": name, "additionalContext": context}}))


if __name__ == "__main__":
    try:
        main()
    except Exception as error:  # A hook failure must never disturb the session.
        print(f"treedb session hook: {error}", file=sys.stderr)
