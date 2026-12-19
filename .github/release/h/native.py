"""Run the extracted Darwin CLI with real launchd and a local fixture inbox."""
import argparse
import http.server
import json
import os
from pathlib import Path
import platform
import pwd
from queue import Empty, Queue
import re
import shlex
import shutil
import subprocess
import sys
import tempfile
import threading
import time
from urllib.parse import parse_qs, urlsplit
import uuid

from packaging import BINARY, NATIVE_TESTS, check_archive, digest, extract_executable, name
from packaging import native_identity, require

LABEL = "com.treedb.codex-bridge"
EVENTS = ("SessionStart", "UserPromptSubmit", "PostToolUse", "Stop")
CURSOR = "msg_0000000000001000_ffffffff"
PEER_BODY = "synthetic peer text that must never be queued"
TARGET = "darwin-arm64"


def until(predicate, failure, seconds=20):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        result = predicate()
        if result:
            return result
        time.sleep(0.1)
    raise ValueError(failure)


def no_wake(queue_file, expected):
    end = time.monotonic() + 2.5
    while time.monotonic() < end:
        actual = queue_file.read_text().splitlines() if queue_file.exists() else []
        require(actual == expected, "unexpected queue activity while idle")
        time.sleep(0.1)


class Inbox(http.server.ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self, session):
        self.session = session
        self.sent = Queue()
        self.connected = threading.Event()
        self.cursor_read = threading.Event()
        self.done = threading.Event()
        super().__init__(("127.0.0.1", 0), Handler)

    def __enter__(self):
        self.worker = threading.Thread(target=self.serve_forever, daemon=True)
        self.worker.start()
        return self

    def __exit__(self, *_args):
        self.done.set()
        self.shutdown()
        self.server_close()
        self.worker.join()

    @property
    def url(self):
        return f"http://127.0.0.1:{self.server_port}/mcp"

    def message(self, sequence, to=None):
        message_id = f"msg_{sequence:016x}_00000001"
        recipient = "codex-" + self.session if to is None else to
        self.sent.put({"id": message_id, "to_agent_id": recipient, "from_agent_id": "fixture",
                       "from_session_id": "fixture-peer", "body": PEER_BODY,
                       "created_at": int(time.time()), "expires_at": int(time.time()) + 120})
        return message_id


class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def event(self, kind, contents):
        self.wfile.write(f"event: {kind}\ndata: {json.dumps(contents)}\n\n".encode())
        self.wfile.flush()

    def do_GET(self):
        route = urlsplit(self.path)
        query = parse_qs(route.query)
        sid = self.server.session
        transport = query.get("transport")
        cursor_only = transport == ["mcp-sse"] and query.get("deliver_unread") == ["false"]
        if (route.path != "/api/messages/stream" or query.get("agent_id") != ["codex-" + sid]
                or query.get("session_id") != [sid]
                or (not cursor_only and transport != ["watch"])):
            self.send_error(400, "incorrect fixture session or transport")
            return
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        try:
            self.event("connected", {"cursor": CURSOR})
            if cursor_only:
                self.server.cursor_read.set()
                return
            self.server.connected.set()
            while not self.server.done.is_set():
                try:
                    self.event("message", self.server.sent.get(timeout=0.25))
                except Empty:
                    continue
        except (BrokenPipeError, ConnectionResetError):
            return


def launch(*args):
    return subprocess.run(["/bin/launchctl", *args], capture_output=True, text=True, timeout=10)


def preflight():
    require(os.environ.get("GITHUB_ACTIONS") == "true"
            and os.environ.get("RUNNER_ENVIRONMENT") == "github-hosted"
            and sys.platform == "darwin" and platform.machine() == "arm64" and os.getuid() != 0,
            "native smoke requires a disposable GitHub-hosted arm64 macOS runner")
    home = Path(pwd.getpwuid(os.getuid()).pw_dir).resolve()
    require(Path.home().resolve() == home and not os.environ.get("CODEX_HOME"),
            "native smoke requires the logged-in runner's default Codex home")
    domain = f"gui/{os.getuid()}"
    service = f"{domain}/{LABEL}"
    require(launch("print", domain).returncode == 0, "runner has no logged-in launchd GUI domain")
    directory = home / ".codex"
    plist = home / "Library" / "LaunchAgents" / f"{LABEL}.plist"
    require(not os.path.lexists(directory) and not os.path.lexists(plist)
            and launch("print", service).returncode != 0, "pre-existing Codex home or bridge service")
    return directory, plist, service


def hooks_at(path):
    return json.loads(path.read_text())


def write_mock(cli, queue_file):
    cli.parent.mkdir(parents=True)
    cli.write_text(f"""#!{sys.executable}
import json
import sys
if sys.argv[1:] == ["queue", "--help"]:
    print("queue --resume")
else:
    with open({str(queue_file)!r}, "a") as out:
        out.write(json.dumps(sys.argv[1:]) + "\\n")
    print("Queued message")
""")
    cli.chmod(0o700)


def exercise(executable, scratch, version):
    codex, plist, service = preflight()
    sid = str(uuid.uuid4())
    env = {key: os.environ[key] for key in ("HOME", "PATH", "LANG", "LC_ALL", "TMPDIR") if key in os.environ}
    env["CODEX_THREAD_ID"] = sid
    queue_file = scratch / "mock-queue.jsonl"
    unrelated = {"hooks": {"Stop": [{"hooks": [{"type": "command", "command": "echo fixture"}]}]}}
    hook_path = codex / "hooks.json"
    bridge = codex / "treedb-bridge"
    state = bridge / "state" / sid
    codex.mkdir(mode=0o700)
    tests = {}

    def run(*command, input_text=None):
        result = subprocess.run(command, env=env, input=input_text, capture_output=True, text=True, timeout=45)
        require(result.returncode == 0, f"{Path(command[0]).name} failed: {result.stderr.strip()}")
        return result.stdout

    try:
        require(run(executable, "version").strip() == f"{BINARY} {version}", "wrong native CLI version")
        hook_path.write_text(json.dumps(unrelated))
        write_mock(codex / "packages" / "app-server-daemon" / "current" / "bin" / "codex", queue_file)
        with Inbox(sid) as inbox:
            setup = (executable, "setup", "--client", "codex", "--url", inbox.url, "--codex-bridge")
            run(*setup)
            installed = hook_path.read_bytes()
            def service_pid():
                result = launch("print", service)
                return re.search(r"(?m)^\s*pid = (\d+)\s*$", result.stdout) if result.returncode == 0 else None

            first = until(service_pid, "bridge service did not start").group(1)
            run(*setup)
            second = service_pid()
            require(installed == hook_path.read_bytes() and second and second.group(1) == first,
                    "bridge install changed on second invocation")
            tests["install-idempotent"] = "pass"
            hooks = hooks_at(hook_path)["hooks"]
            require(set(hooks) == set(EVENTS), "unexpected hook events")
            parsed = {}
            for event in EVENTS:
                groups = hooks[event]
                base = unrelated["hooks"].get(event, [])
                require(len(groups) == len(base) + 1 and groups[:len(base)] == base,
                        f"unrelated or duplicate hook groups at {event}")
                command = shlex.split(groups[-1]["hooks"][0]["command"])
                require(command[1:] == ["-I", str(bridge / "hook.py")], f"wrong {event} hook executable")
                parsed[event] = command
            tests["four-hooks"] = "pass"

            def hook(event):
                return json.loads(run(*parsed[event], input_text=json.dumps(
                    {"session_id": sid, "hook_event_name": event})))

            def seen(message):
                return (state / "seen").exists() and message in (state / "seen").read_text().splitlines()

            hook("SessionStart")
            require(inbox.connected.wait(20), "no watch stream for the full session UUID and alias")
            tests["session-routing"] = "pass"
            active = inbox.message(0x0F00)
            until(lambda: seen(active), "active direct event was not processed")
            reminder = hook("PostToolUse").get("hookSpecificOutput", {}).get("additionalContext", "")
            require(sid in reminder and "codex-" + sid in reminder and PEER_BODY not in reminder
                    and hook("PostToolUse") == {} and not queue_file.exists(),
                    "active hook did not emit exactly one safe reminder")
            tests["active-reminder"] = "pass"

            run(bridge / "bridge", "arm", "--minutes", "1")
            require(inbox.cursor_read.is_set() and (state / "cursor").read_text() == CURSOR,
                    "arm did not sample the fixture cursor")
            hook("Stop")
            for sequence, to, result in ((0x1001, "*", "no-idle-broadcast"),
                                         (0x0F01, None, "no-replayed-direct")):
                message = inbox.message(sequence, to)
                until(lambda: seen(message), f"{result} event was not processed")
                no_wake(queue_file, [])
                require((state / "arm").is_file(), f"{result} consumed the arm")
                tests[result] = "pass"
            fresh = inbox.message(0x1002)
            until(lambda: queue_file.exists() and queue_file.stat().st_size, "fresh direct event did not wake")
            lines = queue_file.read_text().splitlines()
            require(len(lines) == 1, "fresh direct event queued more than once")
            call = json.loads(lines[0])
            require(call[:4] == ["queue", "--thread", sid, "--message"] and len(call) == 6
                    and call[-1] == "--resume" and "codex-" + sid in call[-2]
                    and PEER_BODY not in call[-2] and not (state / "arm").exists(),
                    "unexpected queued turn or arm state")
            until(lambda: seen(fresh), "fresh event was not persisted as seen")
            # A consumed idle arm can stop its watcher. Resume the real session
            # before sending a replay and a sentinel on the same stream.
            hook("SessionStart")
            inbox.message(0x1002)
            sentinel = inbox.message(0x1003)
            until(lambda: seen(sentinel), "post-wake direct event was not processed")
            no_wake(queue_file, lines)
            tests["single-armed-direct"] = "pass"
            run(executable, "setup", "--client", "codex", "--remove-codex-bridge")
            until(lambda: launch("print", service).returncode != 0, "bridge remained loaded")
            require(not (bridge.exists() or plist.exists()) and hooks_at(hook_path) == unrelated,
                    "removal left bridge files or changed the unrelated hooks")
            tests["service-removal"] = "pass"
    finally:
        try:
            if launch("print", service).returncode == 0:
                launch("bootout", service)
                until(lambda: launch("print", service).returncode != 0, "cleanup left the GUI LaunchAgent loaded")
        finally:
            plist.unlink(missing_ok=True)
            shutil.rmtree(codex)
    require(tests == dict.fromkeys(NATIVE_TESTS, "pass"), "incomplete native smoke")
    return tests


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--source", type=Path, required=True)
    parser.add_argument("--archive", type=Path, required=True)
    parser.add_argument("--version", required=True)
    parser.add_argument("--sha", required=True)
    parser.add_argument("--out", type=Path, required=True)
    args = parser.parse_args()
    try:
        require(args.archive.name == name(args.version, TARGET), "unexpected Darwin archive")
        revision = subprocess.check_output(
            ["git", "-C", args.source, "rev-parse", "HEAD"], text=True, timeout=20).strip()
        require(revision == args.sha, "native script sources differ from the pinned commit")
        checksum = digest(args.archive)
        check_archive(args.source, args.archive, TARGET, checksum)
        with tempfile.TemporaryDirectory(prefix="mcp-launchd-") as work:
            scratch = Path(work)
            executable = scratch / BINARY
            extract_executable(args.archive, executable)
            tests = exercise(executable, scratch, args.version)
        request = {"consumer_shas": {"mcp": args.sha}, "module_versions": {"mcp": args.version}}
        report = native_identity(request, args.archive.name, checksum,
                                 int(os.environ["GITHUB_RUN_ID"]), int(os.environ["GITHUB_RUN_ATTEMPT"]))
        args.out.write_text(json.dumps(dict(report, tests=tests), sort_keys=True) + "\n")
    except (ValueError, KeyError, OSError, subprocess.SubprocessError) as error:
        sys.exit(f"native smoke: {error}")


if __name__ == "__main__":
    main()
