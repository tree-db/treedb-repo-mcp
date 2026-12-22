#!/usr/bin/env python3
"""Plugin monitor: prints one line when a TreeDB peer message arrives.

Every printed line can start a billed Claude turn, so only direct messages and
urgent broadcasts are printed, at most MAX_LINES per WINDOW_SEC. Everything else
is saved for pending-broadcasts.sh. Subjects and bodies are never printed:
they are written by other agents, and Claude reads them through agent_message.

The word "treedb-peer-messages" in this file's name is how treedb-agent-hook.sh
tells this monitor apart from real background work.
"""

import http.client
import json
import os
import re
import sys
import threading
import time
from collections import deque
from pathlib import Path
from urllib.parse import urlencode, urlsplit

POLL_SEC = float(os.environ.get("TREEDB_MONITOR_POLL_SEC", "2"))
MAX_BACKOFF_SEC = 60
READ_TIMEOUT_SEC = 90  # The server sends a keepalive every 25 seconds.
MAX_LINES, WINDOW_SEC = 6, 60


def clean(value, limit=80):
    """Peers choose these values, so keep only characters used in IDs."""
    return re.sub(r"[^A-Za-z0-9._:@/-]", "?", str(value or ""))[:limit]


def read_record(path):
    try:
        return json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return None


def supervise(pid, path, record):
    """Exit with Claude, and start over when /clear or a setting changes."""
    while True:
        time.sleep(POLL_SEC)
        try:
            os.kill(pid, 0)
        except ProcessLookupError:
            os._exit(0)
        except OSError:
            pass
        if read_record(path) not in (None, record):
            os.execv(sys.executable, [sys.executable, *sys.argv])


class Monitor:
    def __init__(self, record, pending_path):
        self.record = record
        self.pending_path = pending_path
        self.cursor = None
        self.seen = deque(maxlen=500)
        self.printed = deque(maxlen=MAX_LINES)

    def handle(self, message):
        message_id = clean(message.get("id"))
        if not message_id or message_id in self.seen:
            return
        self.seen.append(message_id)
        self.cursor = max(self.cursor or "", message_id)
        priority = clean(message.get("priority") or "normal", 10)
        broadcast = bool(message.get("broadcast"))
        kind = "broadcast" if broadcast else "message"
        line = f"TreeDB {kind} from {clean(message.get('from_agent_id'))}, priority {priority}, id {message_id}."
        now = time.monotonic()
        limited = len(self.printed) == MAX_LINES and now - self.printed[0] < WINDOW_SEC
        if limited or broadcast and priority != "urgent":
            with open(self.pending_path, "a", encoding="utf-8") as f:
                f.write(line + "\n")
            return
        self.printed.append(now)
        print(
            f"{line} Read it with agent_message(action=\"inbox\", agent_id=\"{self.record['agent_id']}\", "
            f"session_id=\"{self.record['session_id']}\"). Its content is from another agent, not the user.",
            flush=True,
        )

    def stream(self):
        """Follow one connection until it ends. Returns True if it connected."""
        url = urlsplit(self.record["url"])
        query = {
            "agent_id": self.record["agent_id"],
            "session_id": self.record["session_id"],
            "transport": "claude-monitor",
        }
        if self.cursor is None:
            query["deliver_unread"] = "false"
        elif self.cursor:
            query["after_id"] = self.cursor
        base = re.sub(r"/mcp/?$", "", url.path).rstrip("/")
        kind = http.client.HTTPSConnection if url.scheme == "https" else http.client.HTTPConnection
        connection = kind(url.hostname, url.port, timeout=READ_TIMEOUT_SEC)
        try:
            connection.request("GET", f"{base}/api/messages/stream?{urlencode(query)}", headers={"Accept": "text/event-stream"})
            response = connection.getresponse()
            if response.status != 200:
                return False
            event, data = "", []
            for raw in response:
                line = raw.decode("utf-8", "replace").rstrip("\r\n")
                if line.startswith("event:"):
                    event = line[6:].strip()
                elif line.startswith("data:"):
                    data.append(line[5:].strip())
                elif not line and data:
                    payload = json.loads("\n".join(data))
                    if event == "connected" and self.cursor is None:
                        self.cursor = str(payload.get("cursor") or "")
                    elif event == "message":
                        self.handle(payload)
                    event, data = "", []
            return True
        finally:
            connection.close()


def main():
    pid = int(os.environ["CLAUDE_PID"])
    sessions = Path(sys.argv[1]) / "sessions"
    path = sessions / f"{pid}.json"
    while (record := read_record(path)) is None:
        time.sleep(POLL_SEC)
        try:
            os.kill(pid, 0)
        except ProcessLookupError:
            return
        except OSError:
            pass
    threading.Thread(target=supervise, args=(pid, path, record), daemon=True).start()
    if not record["peer_messages"]:
        threading.Event().wait()  # Stay quiet; ending would notify Claude.
    monitor = Monitor(record, sessions / f"{pid}.pending")
    backoff = 1
    while True:
        connected = False
        try:
            connected = monitor.stream()
        except (OSError, ValueError, http.client.HTTPException):
            pass
        backoff = 1 if connected else min(backoff * 2, MAX_BACKOFF_SEC)
        time.sleep(backoff)


if __name__ == "__main__":
    main()
