"""Validate release archives and their native smoke evidence."""
import hashlib
import json
from pathlib import Path
import re
import subprocess
import tarfile
import tempfile

BINARY = "treedb-repo-mcp"
ARCHIVE_FILES = {BINARY, "README.md", "llms.txt", "LICENSE"}
TARGETS = ("linux-amd64", "linux-arm64", "darwin-amd64", "darwin-arm64")
BRIDGE_FILES = ("install.py", "bridge.py", "hook.py")
VERSION = re.compile(r"v[0-9]+\.[0-9]+\.[0-9]+(?:[-+][A-Za-z0-9.+-]+)?")
MAX_FILE_SIZE = 128 * 1024 * 1024
NATIVE_TESTS = (
    "install-idempotent", "four-hooks", "session-routing", "active-reminder",
    "no-idle-broadcast", "no-replayed-direct", "single-armed-direct", "service-removal",
)


def require(condition, message):
    if not condition:
        raise ValueError(message)


def digest(path):
    hasher = hashlib.sha256()
    with path.open("rb") as stream:
        for block in iter(lambda: stream.read(1024 * 1024), b""):
            hasher.update(block)
    return hasher.hexdigest()


def name(version, target):
    require(VERSION.fullmatch(version) and target in TARGETS, "invalid archive version or target")
    return f"{BINARY}_{version}_{target.replace('-', '_')}.tar.gz"


def bridge_payloads(source, executable):
    payload = executable.read_bytes()
    bridge = source / "cmd" / BINARY / "codexbridge"
    for script in BRIDGE_FILES:
        expected = (bridge / script).read_bytes()
        require(expected and expected in payload, f"missing embedded bridge script {script}")


def extract_executable(archive, destination):
    with tarfile.open(archive, "r:gz") as source:
        members = {}
        for member in source:
            require(member.name in ARCHIVE_FILES and member.name not in members
                    and member.isfile() and 0 < member.size <= MAX_FILE_SIZE,
                    f"invalid archive member: {member.name}")
            members[member.name] = member
        require(members.keys() == ARCHIVE_FILES, f"missing members in {archive.name}")
        executable = members[BINARY]
        require(executable.mode & 0o111, f"archive CLI is not executable: {archive.name}")
        with source.extractfile(executable) as stream:
            destination.write_bytes(stream.read())
        destination.chmod(0o700)


def check_archive(source, archive, target, expected_digest, request=None, mode=None):
    require(digest(archive) == expected_digest, f"archive checksum mismatch: {archive.name}")
    with tempfile.TemporaryDirectory(prefix="mcp-archive-") as scratch:
        executable = Path(scratch) / BINARY
        extract_executable(archive, executable)
        if target.startswith("darwin-"):
            bridge_payloads(source, executable)
        if request is not None:
            data = subprocess.check_output(["go", "version", "-m", executable], text=True, timeout=45)
            check_build_info(data, target, request, mode)


def check_build_info(data, target, request, mode):
    os_name, architecture = target.split("-")
    records = [line.strip().split("\t") for line in data.splitlines()[1:]]
    settings = dict(record[1].split("=", 1) for record in records if record[0] == "build")
    require(["path", f"github.com/tree-db/{BINARY}/cmd/{BINARY}"] in records,
            f"wrong CLI module path in {target}")
    for key, value in {"GOOS": os_name, "GOARCH": architecture, "CGO_ENABLED": "0",
                       "vcs.revision": request["consumer_shas"]["mcp"]}.items():
        require(settings.get(key) == value, f"wrong {key} in {target} executable")
    engine = [i for i, record in enumerate(records) if record[:2] == ["dep", "treedb.dev"]]
    require(len(engine) == 1, f"missing embedded engine module in {target}")
    index = engine[0]
    replacement = records[index + 1] if index + 1 < len(records) else []
    if mode == "candidate":
        require(len(replacement) >= 2 and replacement[0] == "=>"
                and Path(replacement[1]).name == "engine",
                f"candidate embedded module must use the pinned engine checkout in {target}")
    else:
        require(replacement[:1] != ["=>"]
                and records[index][2] == request["module_versions"]["engine"]
                and settings.get("vcs.modified") == "false",
                f"released executable must embed the clean requested engine version in {target}")


def native_identity(request, archive, checksum, run_id, attempt):
    return {
        "candidate_sha": request["consumer_shas"]["mcp"],
        "version": request["module_versions"]["mcp"],
        "archive": archive,
        "archive_sha256": checksum,
        "run_id": run_id,
        "run_attempt": attempt,
        "target": "darwin-arm64",
    }


def check_native(report, request, archive, checksum, run_id, run_attempt):
    identity = native_identity(request, archive, checksum, run_id, run_attempt)
    require(set(report) == (identity.keys() | {"tests"})
            and all(report[key] == value for key, value in identity.items()),
            "native report identity differs from the pinned archive or run attempt")
    require(report["tests"] == dict.fromkeys(NATIVE_TESTS, "pass"), "incomplete native smoke coverage")
    return hashlib.sha256(json.dumps(report, separators=(",", ":"), sort_keys=True).encode()).hexdigest()
