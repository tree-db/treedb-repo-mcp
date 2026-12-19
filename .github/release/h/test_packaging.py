import io
import json
from pathlib import Path
import tarfile
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from packaging import (
    ARCHIVE_FILES, BINARY, BRIDGE_FILES, NATIVE_TESTS, check_archive, check_build_info, check_native, digest,
    name, native_identity,
)
from qualify import TESTS, combine, required_passes


class Archives(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        payloads = self.root / "cmd" / BINARY / "codexbridge"
        payloads.mkdir(parents=True)
        self.scripts = {}
        for script in BRIDGE_FILES:
            self.scripts[script] = f"# Embedded fixture script {script}\n".encode()
            (payloads / script).write_bytes(self.scripts[script])

    def write_archive(self, payload, target="darwin-arm64", extra=None):
        path = self.root / name("v0.23.10", target)
        with tarfile.open(path, "w:gz") as bundle:
            for filename in sorted(ARCHIVE_FILES | ({extra} if extra else set())):
                content = payload if filename == BINARY else b"fixture"
                member = tarfile.TarInfo(filename)
                member.size = len(content)
                member.mode = 0o755 if filename == BINARY else 0o644
                bundle.addfile(member, io.BytesIO(content))
        return path

    def test_validly_named_and_checksummed_cli_without_bridge_fails(self):
        archive = self.write_archive(b"a CLI with a version command only")
        with self.assertRaisesRegex(ValueError, "missing embedded bridge"):
            check_archive(self.root, archive, "darwin-arm64", digest(archive))

    def test_both_darwin_archives_carry_embedded_scripts(self):
        for target in ("darwin-amd64", "darwin-arm64"):
            with self.subTest(target=target):
                archive = self.write_archive(b"header" + b"padding".join(self.scripts.values()), target)
                check_archive(self.root, archive, target, digest(archive))

    def test_checksum_and_archive_members_are_checked(self):
        archive = self.write_archive(b"cli", extra="../escaped")
        with self.assertRaisesRegex(ValueError, "checksum"):
            check_archive(self.root, archive, "darwin-arm64", "0" * 64)
        with self.assertRaisesRegex(ValueError, "invalid archive member"):
            check_archive(self.root, archive, "darwin-arm64", digest(archive))


class Evidence(unittest.TestCase):
    request = {
        "consumer_shas": {"mcp": "a" * 40},
        "module_versions": {"engine": "v0.1.24", "mcp": "v0.23.10"},
    }

    def test_native_identity_needs_full_coverage_of_this_attempt(self):
        archive = name("v0.23.10", "darwin-arm64")
        args = (self.request, archive, "a" * 64, 10, 2)
        report = native_identity(*args)
        report["tests"] = dict.fromkeys(NATIVE_TESTS, "pass")
        self.assertRegex(check_native(report, *args), r"^[a-f0-9]{64}$")
        with self.assertRaisesRegex(ValueError, "attempt"):
            check_native(report, *args[:-1], 3)
        report["tests"].pop("service-removal")
        with self.assertRaisesRegex(ValueError, "coverage"):
            check_native(report, *args)

    def test_binary_identity_rejects_wrong_module_and_cross_target(self):
        data = "\n".join((
            "mcp: go1.26.3", f"\tpath\tgithub.com/tree-db/{BINARY}/cmd/{BINARY}",
            "\tdep\ttreedb.dev\tv0.1.24\th1:sum", "\tbuild\tGOOS=darwin", "\tbuild\tGOARCH=arm64",
            "\tbuild\tCGO_ENABLED=0", "\tbuild\tvcs.revision=" + "a" * 40, "\tbuild\tvcs.modified=false",
        ))
        check_build_info(data, "darwin-arm64", self.request, "released")
        with self.assertRaisesRegex(ValueError, "GOARCH"):
            check_build_info(data, "darwin-amd64", self.request, "released")
        with self.assertRaisesRegex(ValueError, "requested engine version"):
            check_build_info(data.replace("v0.1.24", "v0.1.23"), "darwin-arm64", self.request, "released")

    def test_required_case_must_run_and_pass(self):
        with tempfile.TemporaryDirectory() as scratch:
            log = Path(scratch) / "tests.jsonl"
            events = [
                {"Package": package, "Test": test, "Action": action}
                for package, test in TESTS.values()
                for action in ("run", "pass")
            ]
            log.write_text("".join(json.dumps(event) + "\n" for event in events))
            self.assertEqual(required_passes([log]), dict.fromkeys(TESTS, "pass"))
            events[-1]["Action"] = "skip"
            log.write_text("".join(json.dumps(event) + "\n" for event in events))
            with self.assertRaisesRegex(ValueError, "server-json"):
                required_passes([log])

    def test_packaging_refuses_a_missing_target(self):
        with tempfile.TemporaryDirectory() as scratch, patch("qualify.validate_contract"):
            builds = Path(scratch)
            for target in ("linux-amd64", "linux-arm64", "darwin-amd64"):
                (builds / name("v0.23.10", target)).touch()
                (builds / f"build-{target}.json").touch()
            args = SimpleNamespace(engine=None, artifacts=builds)
            with self.assertRaisesRegex(ValueError, "archive matrix is incomplete"):
                combine(args, self.request)


class Shutdown(unittest.TestCase):
    def test_failed_shutdown(self):
        from qualify import isolated_daemon
        with tempfile.TemporaryDirectory() as tmp, patch("qualify.subprocess.Popen") as popen, \
                patch("qualify.socket.socket"), patch("qualify.os.killpg"):
            daemon = popen.return_value.__enter__.return_value
            daemon.poll.return_value = None
            daemon.wait.return_value = 42
            with self.assertRaisesRegex(ValueError, "shutdown"):
                with isolated_daemon("fixture", [], Path(tmp)/"socket", {}, Path(tmp)/"log"):
                    pass
