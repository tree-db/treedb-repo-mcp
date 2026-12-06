"""End-to-end stdlib unittest suite for treedb-mem0 against a real TreeDB binary."""

from __future__ import annotations

import os
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path

# Allow running via `python3 -m unittest discover -s adapters/mem0/tests -v`
ADAPTER_ROOT = Path(__file__).resolve().parents[1]
REPO_ROOT = ADAPTER_ROOT.parents[1]
if str(ADAPTER_ROOT) not in sys.path:
    sys.path.insert(0, str(ADAPTER_ROOT))

from treedb_mem0 import (  # noqa: E402
    OutputData,
    TreeDBGraphStore,
    TreeDBMem0Client,
    TreeDBVectorStore,
    register_with_mem0,
)


def _find_free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


def _resolve_binary() -> str:
    env_bin = os.environ.get("TREEDB_MCP_BIN")
    if env_bin and os.path.isfile(env_bin) and os.access(env_bin, os.X_OK):
        return env_bin
    for cand in (
        REPO_ROOT / "bin" / "treedb-repo-mcp",
        REPO_ROOT / "treedb-repo-mcp",
    ):
        if cand.is_file() and os.access(cand, os.X_OK):
            return str(cand)
    which = shutil.which("treedb-repo-mcp")
    if which:
        return which
    raise RuntimeError(
        "treedb-repo-mcp binary not found; set TREEDB_MCP_BIN or build ./cmd/treedb-repo-mcp"
    )


class _ServerProc:
    def __init__(self, binary: str, data_dir: str) -> None:
        self.binary = binary
        self.data_dir = data_dir
        self.port = _find_free_port()
        self.url = f"http://127.0.0.1:{self.port}"
        self.proc: subprocess.Popen[bytes] | None = None

    def start(self) -> None:
        cmd = [
            self.binary,
            "memory-serve",
            "--data-dir",
            self.data_dir,
            "--http",
            f"127.0.0.1:{self.port}",
            "--enable-mem0-api",
        ]
        self.proc = subprocess.Popen(
            cmd,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
        )
        client = TreeDBMem0Client(self.url, timeout=2.0)
        deadline = time.monotonic() + 20.0
        last_err: Exception | None = None
        try:
            while time.monotonic() < deadline:
                if self.proc.poll() is not None:
                    stderr = self.proc.stderr.read().decode("utf-8", errors="replace") if self.proc.stderr else ""
                    raise RuntimeError(f"treedb-repo-mcp exited early ({self.proc.returncode}): {stderr}")
                try:
                    health = client.health()
                    if health.get("ok") and health.get("mem0_api"):
                        return
                except Exception as exc:
                    last_err = exc
                time.sleep(0.05)
        finally:
            client.close()
        self.stop()
        raise RuntimeError(f"Timed out waiting for {self.url}/health: {last_err}")

    def stop(self) -> None:
        if self.proc is None:
            return
        if self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait(timeout=5)
        if self.proc.stdout:
            self.proc.stdout.close()
        if self.proc.stderr:
            self.proc.stderr.close()
        self.proc = None


class TestTreeDBMem0Adapter(unittest.TestCase):
    def setUp(self) -> None:
        self.binary = _resolve_binary()
        self.tmpdir = tempfile.mkdtemp(prefix="treedb_mem0_test_")
        self.srv = _ServerProc(self.binary, self.tmpdir)
        self.srv.start()

    def tearDown(self) -> None:
        self.srv.stop()
        shutil.rmtree(self.tmpdir, ignore_errors=True)

    def test_vector_and_graph_full_lifecycle_and_reopen(self) -> None:
        client = TreeDBMem0Client(self.srv.url)
        vec = TreeDBVectorStore(
            collection_name="memories",
            embedding_model_dims=4,
            metric="cosine",
            client=client,
        )
        graph = TreeDBGraphStore(client=client)

        # Collection list & info
        self.assertIn("memories", vec.list_cols())
        info = vec.col_info()
        self.assertEqual(info["name"], "memories")
        self.assertEqual(info["vector_size"], 4)
        self.assertEqual(info["metric"], "cosine")
        self.assertEqual(info["points_count"], 0)

        # Insert batch
        inserted_ids = vec.insert(
            vectors=[
                [1.0, 0.0, 0.0, 0.0],
                [0.95, 0.05, 0.0, 0.0],
                [0.0, 1.0, 0.0, 0.0],
                [0.0, 0.0, 1.0, 0.0],
            ],
            payloads=[
                {"user_id": "alice", "category": "food", "rank": 10, "data": "loves ramen"},
                {"user_id": "bob", "category": "food", "rank": 5, "data": "loves sushi"},
                {"user_id": "alice", "category": "work", "rank": 20, "data": "maintains treedb"},
                {"user_id": "alice", "category": "hobby", "rank": 2, "data": "plays go"},
            ],
            ids=["m1", "m2", "m3", "m4"],
        )
        self.assertEqual(inserted_ids, ["m1", "m2", "m3", "m4"])
        self.assertEqual(vec.col_info()["points_count"], 4)

        # Unfiltered search (mem0 signature: query, vectors, limit)
        hits = vec.search("ramen", vectors=[1.0, 0.0, 0.0, 0.0], limit=2)
        self.assertEqual(len(hits), 2)
        self.assertIsInstance(hits[0], OutputData)
        self.assertEqual(hits[0].id, "m1")
        self.assertEqual(hits[1].id, "m2")
        self.assertIsNotNone(hits[0].score)

        # Filtered search (user_id=alice excludes m2)
        alice_hits = vec.search(
            "ramen",
            vectors=[1.0, 0.0, 0.0, 0.0],
            limit=2,
            filters={"user_id": "alice"},
        )
        self.assertEqual(len(alice_hits), 2)
        self.assertEqual(alice_hits[0].id, "m1")
        for h in alice_hits:
            self.assertEqual(h.payload["user_id"], "alice")

        # Get & update
        got = vec.get("m1")
        self.assertIsNotNone(got)
        assert got is not None
        self.assertEqual(got.payload["data"], "loves ramen")

        updated = vec.update(
            "m1",
            payload={"user_id": "alice", "category": "food", "rank": 99, "data": "loves tonkotsu ramen"},
        )
        self.assertEqual(updated.payload["data"], "loves tonkotsu ramen")
        self.assertEqual(vec.get("m1").payload["rank"], 99)

        # List with filter
        listed, _ = vec.list(filters={"user_id": "alice"}, limit=10)
        self.assertEqual({item.id for item in listed}, {"m1", "m3", "m4"})

        # Delete single point
        self.assertTrue(vec.delete("m4"))
        self.assertIsNone(vec.get("m4"))
        self.assertEqual(vec.col_info()["points_count"], 3)

        # Graph store: add, search, get_all
        add_res = graph.add(
            relations=[
                {"source": "Alice", "relationship": "works_at", "destination": "Acme", "source_type": "person", "destination_type": "org"},
                {"source": "Alice", "relationship": "builds", "destination": "TreeDB"},
            ],
            filters={"user_id": "alice"},
        )
        self.assertEqual(add_res["added"], 2)
        graph.add(
            relations=[
                {"source": "Alice", "relationship": "met", "destination": "Bob"},
            ],
            filters={"user_id": "bob"},
        )

        alice_rels = graph.search(filters={"user_id": "alice"}, entities=["Alice"], limit=10)
        self.assertEqual(len(alice_rels), 2)
        self.assertEqual({r["destination"] for r in alice_rels}, {"Acme", "TreeDB"})

        bob_all = graph.get_all(filters={"user_id": "bob"})
        self.assertEqual(len(bob_all), 1)
        self.assertEqual(bob_all[0]["destination"], "Bob")

        # Close client & restart server to verify crash/reopen durability!
        client.close()
        self.srv.stop()
        self.srv = _ServerProc(self.binary, self.tmpdir)
        self.srv.start()

        client2 = TreeDBMem0Client(self.srv.url)
        vec2 = TreeDBVectorStore(
            collection_name="memories",
            embedding_model_dims=4,
            client=client2,
            auto_create=False,
        )
        graph2 = TreeDBGraphStore(client=client2)

        self.assertIn("memories", vec2.list_cols())
        self.assertEqual(vec2.col_info()["points_count"], 3)
        self.assertEqual(vec2.get("m1").payload["data"], "loves tonkotsu ramen")

        reopen_hits = vec2.search(
            "ramen",
            vectors=[1.0, 0.0, 0.0, 0.0],
            limit=1,
            filters={"user_id": "alice"},
        )
        self.assertEqual(len(reopen_hits), 1)
        self.assertEqual(reopen_hits[0].id, "m1")

        reopen_rels = graph2.search(filters={"user_id": "alice"}, entities=["alice"])
        self.assertEqual(len(reopen_rels), 2)

        # Graph delete_all (scoped)
        del_res = graph2.delete_all(filters={"user_id": "bob"})
        self.assertEqual(del_res["deleted"], 1)
        self.assertEqual(len(graph2.get_all(filters={"user_id": "bob"})), 0)
        self.assertEqual(len(graph2.get_all(filters={"user_id": "alice"})), 2)

        # Reset & delete_col
        vec2.reset()
        self.assertEqual(vec2.col_info()["points_count"], 0)
        self.assertEqual(len(vec2.search("ramen", vectors=[1.0, 0.0, 0.0, 0.0], limit=5)), 0)

        self.assertTrue(vec2.delete_col())
        self.assertNotIn("memories", vec2.list_cols())

        # register_with_mem0 should return bool without raising even if mem0ai is absent
        self.assertIsInstance(register_with_mem0(), bool)
        client2.close()


if __name__ == "__main__":
    unittest.main()
