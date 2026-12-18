import fcntl
import json
import os
import pathlib
import shlex
import subprocess
import tempfile
import time
import unittest
from types import SimpleNamespace
from unittest.mock import patch

import bridge
import hook
import install


class Checks(unittest.TestCase):
    def setUp(self):
        self.sid = "11111111-1111-1111-1111-111111111111"
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        p = patch.object(hook, "ROOT", pathlib.Path(tmp.name))
        p.start()
        self.addCleanup(p.stop)
        self.d = hook.directory(self.sid)
        bridge.write(self.d / "cursor", "msg_0000000000000001_ffffffff")
        self.m = {
            "id": "msg_1",
            "to_agent_id": "my-agent",
            "created_at": int(time.time()),
            "body": "FORBIDDEN",
        }

    def event(self, e):
        return hook.hook(e, {"session_id": self.sid})

    def test_active(self):
        self.event("SessionStart")
        bridge.on_message(self.d, self.m)
        self.assertIn("additionalContext", str(self.event("PostToolUse")))
        bridge.on_message(self.d, self.m)
        self.assertFalse(self.event("PostToolUse"))

    @patch("bridge.subprocess.check_output")
    def test_arm_requires_server_cursor(self, query):
        settings = {"mcp": "treedb-repo-mcp", "url": "http://localhost/mcp"}
        query.return_value = "msg_0000000000000002_ffffffff\n"
        bridge.arm_wait(self.d, 1, settings)
        self.assertIn("--cursor-only", query.call_args.args[0])
        self.assertEqual((self.d / "cursor").read_text(), query.return_value.strip())
        query.return_value = ""
        with self.assertRaises(ValueError):
            bridge.arm_wait(self.d, 1, settings)
        self.assertFalse((self.d / "arm").exists())

    def test_only_server_cursor_controls_freshness(self):
        d = self.d
        bridge.write(d / "arm", str(time.time() + 60))
        for offset in (-3600, 3600):
            now = time.time_ns() + offset * 10**9
            bridge.write(d / "cursor", f"msg_{now:016x}_ffffffff")
            bridge.on_message(d, dict(self.m, id=f"msg_{now:016x}_00000001"))
            self.assertFalse((d / "trigger").exists())
            fresh = f"msg_{now + 1:016x}_00000001"
            bridge.on_message(d, dict(self.m, id=fresh, expires_at=now // 10**9 + 300))
            self.assertEqual((d / "trigger").read_text(), fresh)
            (d / "trigger").unlink()

    @patch("bridge.subprocess.Popen")
    def test_broadcast_only_reminds_at_hook(self, run):
        d = self.d
        bridge.write(d / "arm", str(time.time() + 50))
        for i, to in enumerate(("*", "ALL", "broadcast", "", "my-agent")):
            self.event("Stop")
            os.utime(d / "activity", (1, 1))
            msg = dict(
                self.m,
                id=f"msg_0000000000000002_{i:08x}",
                to_agent_id=to,
                broadcast=to == "my-agent",
            )
            bridge.on_message(d, msg)
            bridge.wake(d, "codex")
            run.assert_not_called()
            reminder = str(self.event("PostToolUse"))
            self.assertIn("additionalContext", reminder)
            self.assertNotIn("FORBIDDEN", reminder)
            self.assertTrue((d / "arm").exists())

    @patch("bridge.subprocess.Popen")
    def test_armed(self, run):
        run.return_value.communicate.return_value = ("Queued message", "")
        run.return_value.returncode = 0

        d = self.d
        bridge.write(d / "arm", str(time.time() + 50))
        self.event("Stop")
        os.utime(d / "activity", (1, 1))
        old = 1
        bridge.on_message(d, dict(self.m, id=f"msg_{old:016x}_00000001"))
        bridge.wake(d, "codex")
        run.assert_not_called()
        bridge.on_message(d, dict(self.m, id=f"msg_{time.time_ns():016x}_00000002"))
        bridge.wake(d, "codex")
        bridge.wake(d, "codex")
        run.assert_called_once()
        self.assertNotIn("FORBIDDEN", str(run.call_args))

    @patch("bridge.subprocess.Popen")
    def test_prompt_and_launch_are_serialized(self, start):
        d = self.d
        bridge.write(d / "arm", str(time.time() + 60))
        self.event("Stop")
        os.utime(d / "activity", (1, 1))
        bridge.on_message(d, dict(self.m, id=f"msg_{time.time_ns():016x}_00000003"))
        proc = start.return_value

        def launching(*args, **kwargs):
            # A concurrent prompt cannot finish cancellation before process start.
            with (
                (d / "transition.lock").open("a") as lock,
                self.assertRaises(BlockingIOError),
            ):
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            return proc

        def waiting(**kwargs):
            # The potentially slow queue response must not block a new hook.
            with (d / "transition.lock").open("a") as lock:
                fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            self.event("UserPromptSubmit")
            return ("Queued message", "")

        start.side_effect = launching
        proc.communicate.side_effect = waiting
        proc.returncode = 0
        bridge.wake(d, "codex")
        self.assertEqual((d / "activity").read_text(), "active")
        start.assert_called_once()

    @patch("bridge.subprocess.Popen")
    def test_prompt_wins_before_launch(self, start):
        bridge.write(self.d / "arm", str(time.time() + 60))
        self.event("Stop")
        bridge.on_message(
            self.d, dict(self.m, id=f"msg_{time.time_ns():016x}_00000004")
        )
        self.assertTrue((self.d / "trigger").exists())
        self.event("UserPromptSubmit")
        self.event("Stop")
        os.utime(self.d / "activity", (1, 1))
        bridge.wake(self.d, "codex")
        start.assert_not_called()

    @patch("bridge.subprocess.Popen")
    def test_unarmed(self, run):

        self.event("Stop")
        os.utime(self.d / "activity", (1, 1))
        bridge.on_message(self.d, self.m)
        bridge.wake(self.d, "codex")
        run.assert_not_called()
        bridge.write(self.d / "arm", str(time.time() + 50))
        self.event("UserPromptSubmit")
        self.assertFalse((self.d / "arm").exists())


class Installation(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory(prefix="O'Connor test home ")
        self.addCleanup(temp.cleanup)
        self.home = pathlib.Path(temp.name)
        self.root = self.home / ".codex/treedb-bridge"
        self.hooks = self.root.parent / "hooks.json"
        self.root.parent.mkdir()
        self.initial = {"hooks": {"Stop": [install.hook_group("echo custom")]}}
        self.hooks.write_text(json.dumps(self.initial))
        self.cli = self.home / "codex"
        self.cli.write_text("#!/bin/sh\necho --resume\n")
        self.cli.chmod(0o700)
        self.env = {
            "CODEX_HOME": str(self.root.parent),
            "PATH": str(self.home) + os.pathsep + os.environ["PATH"],
            "CODEX_THREAD_ID": "11111111-1111-1111-1111-111111111111",
        }
        self.running = False
        self.starts = 0
        for p in (
            patch.dict(os.environ, self.env),
            patch.object(install, "launch", self.launch),
        ):
            p.start()
            self.addCleanup(p.stop)

    def launch(self, action, *args, **kwargs):
        if action == "bootstrap":
            self.starts += 1
            self.running = True
        elif action == "bootout":
            self.running = False
        return SimpleNamespace(returncode=int(not self.running))

    def setup_action(self, action):
        assets = {
            n: pathlib.Path(__file__).with_name(n).read_text()
            for n in ("hook.py", "bridge.py")
        }
        install.configure(
            self.home,
            action,
            str(self.home / "watch"),
            "https://example.org/mcp",
            assets,
        )

    def test_install(self):
        self.setup_action("check")
        self.assertFalse(self.root.exists())
        self.setup_action("install")
        self.setup_action("install")
        self.assertEqual(self.starts, 1)
        hooks = json.loads(self.hooks.read_text())["hooks"]
        self.assertEqual(len(hooks["Stop"]), 2)
        command = hooks["SessionStart"][0]["hooks"][0]["command"]
        subprocess.run(
            shlex.split(command),
            input=json.dumps(
                {
                    "session_id": self.env["CODEX_THREAD_ID"],
                    "hook_event_name": "SessionStart",
                }
            ),
            text=True,
            check=True,
        )
        wrapper = self.root / "bridge"
        self.assertIn("active", subprocess.check_output([wrapper, "status"], text=True))
        self.setup_action("remove")
        self.assertEqual(json.loads(self.hooks.read_text()), self.initial)
        self.assertFalse(self.running)
        self.setup_action("install")
        (self.root / "bridge.py").write_text("custom")
        with self.assertRaises(ValueError):
            self.setup_action("remove")

    def test_edited_hook_in_quoted_path(self):
        self.setup_action("install")
        config = json.loads(self.hooks.read_text())
        config["hooks"]["Stop"][-1]["hooks"][0]["timeout"] = 10
        self.hooks.write_text(json.dumps(config))
        for action in ("install", "remove"):
            with self.assertRaisesRegex(ValueError, "edited Stop"):
                self.setup_action(action)
            self.assertEqual(json.loads(self.hooks.read_text()), config)
            self.assertTrue(self.running)

    def test_rollback(self):
        with (
            patch.object(
                install,
                "launch",
                side_effect=[SimpleNamespace(returncode=1), OSError("bootstrap")],
            ),
            self.assertRaises(OSError),
        ):
            self.setup_action("install")
        self.assertEqual(json.loads(self.hooks.read_text()), self.initial)
        self.assertFalse(self.root.exists())
        self.hooks.write_text("{")
        with self.assertRaises(ValueError):
            self.setup_action("check")
        self.assertEqual(self.hooks.read_text(), "{")
