"""Installer invoked by the embedded setup command. Only the bridge owns its files."""

import hashlib
import json
import os
import plistlib
import shlex
import shutil
import subprocess
import sys
import tempfile
import time
from pathlib import Path

LABEL = "com.treedb.codex-bridge"
EVENTS = ("SessionStart", "UserPromptSubmit", "PostToolUse", "Stop")
DOMAIN = f"gui/{os.getuid()}"


def atomic(path, data, mode=0o600):
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as tmp:
        tmp.write(data)
    try:
        os.chmod(tmp.name, mode)
        os.replace(tmp.name, path)
    finally:
        Path(tmp.name).unlink(missing_ok=True)


def encoded(obj):
    return (json.dumps(obj, indent=2, ensure_ascii=False) + "\n").encode()


def launch(*args, check=True):
    return subprocess.run(
        ["/bin/launchctl", *args], check=check, capture_output=True, timeout=20
    )


def hook_group(command):
    return {"hooks": [{"type": "command", "command": command, "timeout": 5}]}


def load_hooks(path, previous, command):
    config = json.loads(path.read_bytes()) if path.exists() else {}
    hooks = config.setdefault("hooks", {})
    for event in EVENTS:
        entries = hooks.get(event, [])
        if not isinstance(entries, list):
            raise TypeError(f"unexpected hooks.json format for {event}")
        if previous:
            old = hook_group(previous)
            if old in entries:
                entries.remove(old)
            if any(
                previous in hook.get("command", "")
                for group in entries
                if isinstance(group, dict)
                for hook in group.get("hooks", [])
                if isinstance(hook, dict) and isinstance(hook.get("command"), str)
            ):
                raise ValueError(f"edited {event} bridge hook, reconcile manually")
        if command:
            entries.append(hook_group(command))
        if entries:
            hooks[event] = entries
        else:
            hooks.pop(event, None)
    return encoded(config)


def configure(home, action, exe, url, assets):
    codex = home / ".codex"
    root = codex / "treedb-bridge"
    plist = home / "Library/LaunchAgents" / (LABEL + ".plist")
    hooks = codex / "hooks.json"
    owner = root / "managed.json"
    if Path(os.environ.get("CODEX_HOME") or codex).resolve() != codex.resolve():
        raise ValueError("Codex bridge requires the default ~/.codex home")
    if (
        (root / "state").is_symlink()
        or root.is_symlink()
        or owner.is_symlink()
        or hooks.is_symlink()
        or plist.is_symlink()
    ):
        raise ValueError("refusing to replace symlinked configuration")
    if (root.exists() or plist.exists()) and not owner.is_file():
        raise ValueError(
            f"unmanaged bridge exists at {root} or {plist}. Back it up and disable it first"
        )
    remove = action == "remove"
    if remove and not owner.exists():
        print("No managed Codex bridge installed")
        return
    previous = json.loads(owner.read_bytes()) if owner.exists() else {}
    paths = {
        name: root / name
        for name in ("bridge.py", "hook.py", "settings.json", "bridge")
    }
    paths["plist"] = plist
    for name, path in paths.items():
        if path.is_symlink() or (
            path.exists()
            and hashlib.sha256(path.read_bytes()).hexdigest()
            != previous.get("hashes", {}).get(name)
        ):
            raise ValueError(f"preserving customized file {path}. Reconcile manually")
    if not remove:
        if sys.version_info < (3, 9):  # noqa: UP036
            raise ValueError("Python 3.9+ required")
        cli = codex / "packages/app-server-daemon/current/bin/codex"
        if not os.access(cli, os.X_OK):
            cli = Path(shutil.which("codex") or "/nonexistent")
        if (
            not os.access(cli, os.X_OK)
            or "--resume"
            not in subprocess.run(
                [str(cli), "queue", "--help"],
                check=True,
                text=True,
                capture_output=True,
                timeout=10,
            ).stdout
        ):
            raise ValueError(
                "install a Codex CLI with queue --resume and start the local daemon"
            )
    py = sys.executable
    command = None if remove else shlex.join([py, "-I", str(root / "hook.py")])
    updated = load_hooks(hooks, previous.get("command"), command)
    running = launch("print", DOMAIN + "/" + LABEL, check=False).returncode == 0
    if running and not previous:
        raise ValueError("unmanaged LaunchAgent with the same name is running")
    if action == "check":
        return
    old = {
        p: p.read_bytes() if p.exists() else None
        for p in [*paths.values(), hooks, owner]
    }
    if not remove:
        data = {k: v.encode() for k, v in assets.items()}
        data["settings.json"] = encoded({"mcp": exe, "url": url, "codex": str(cli)})
        data["bridge"] = (
            "#!/bin/sh\nexec "
            + shlex.join([py, "-I", str(root / "bridge.py")])
            + ' "$@"\n'
        ).encode()
        data["plist"] = plistlib.dumps(
            {
                "Label": LABEL,
                "ProgramArguments": [str(root / "bridge"), "run"],
                "KeepAlive": True,
                "RunAtLoad": True,
                "ThrottleInterval": 15,
                "StandardOutPath": str(root / "events.log"),
                "StandardErrorPath": str(root / "errors.log"),
            }
        )
        if (
            running
            and updated == old[hooks]
            and all(old[path] == data[name] for name, path in paths.items())
        ):
            print("Codex bridge already configured")
            return
    if running:
        service = DOMAIN + "/" + LABEL
        launch("bootout", service)
        # bootout can return before launchd has retired the service label.
        deadline = time.monotonic() + 15
        while launch("print", service, check=False).returncode == 0:
            if time.monotonic() >= deadline:
                raise TimeoutError("LaunchAgent still stopping. Retry setup.")
            time.sleep(0.1)
    try:
        if remove:
            if hooks.exists():
                atomic(hooks, updated)
            plist.unlink(missing_ok=True)
            backup = Path(tempfile.mkdtemp(prefix="treedb-bridge-backup-", dir=codex))
            root.rename(backup / "treedb-bridge")
            print(f"Removed Codex bridge. Local files archived under {backup}")
            return
        root.mkdir(mode=0o700, parents=True, exist_ok=True)
        (root / "state").mkdir(mode=0o700, exist_ok=True)
        for name, path in paths.items():
            atomic(path, data[name], 0o700 if name == "bridge" else 0o600)
        atomic(
            owner,
            encoded(
                {
                    "command": command,
                    "hashes": {
                        k: hashlib.sha256(v).hexdigest() for k, v in data.items()
                    },
                }
            ),
        )
        atomic(hooks, updated)
        launch("bootstrap", DOMAIN, str(plist))
        print(
            f"Installed {root}/bridge. Review the four hooks in Codex /hooks, then start a new thread."
        )
    except Exception:
        for path, contents in old.items():
            if contents is None:
                path.unlink(missing_ok=True)
            else:
                atomic(path, contents, 0o700 if path == paths["bridge"] else 0o600)
        if not previous and root.exists():
            for directory in (root / "state", root):
                try:
                    directory.rmdir()
                except OSError:
                    pass
        if running:
            launch("bootstrap", DOMAIN, str(plist))
        raise


if __name__ == "__main__":
    try:
        configure(Path.home(), *sys.argv[1:], json.load(sys.stdin))
    except (OSError, ValueError, TypeError, subprocess.SubprocessError) as err:
        sys.exit(f"TreeDB Codex bridge: {err}")
