"""Stdlib unittest suite for integrations/mem0-treedb against a local HTTP MCP mock."""

from __future__ import annotations

from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import threading
import unittest
from typing import Any, Dict, List

from treedb_mem0 import (
    OutputData,
    TreeDBGraphStore,
    TreeDBMCPClient,
    TreeDBMCPError,
    TreeDBVectorStore,
)


class _MockTreeDBState:
    def __init__(self) -> None:
        self.memories: Dict[str, Dict[str, Any]] = {}
        self.edges: Dict[str, Dict[str, Any]] = {}
        self._mem_seq = 0
        self._edge_seq = 0
        self.calls: List[Dict[str, Any]] = []

    def handle_tool(self, name: str, args: Dict[str, Any]) -> Dict[str, Any]:
        self.calls.append({"name": name, "arguments": args})

        if name == "memory_retain":
            self._mem_seq += 1
            mem_id = f"mem_{self._mem_seq}"
            supersedes = args.get("supersedes_id")
            if supersedes and supersedes in self.memories:
                self.memories[supersedes]["active"] = False
            rec = {
                "id": mem_id,
                "namespace": args.get("namespace", "default"),
                "kind": args.get("kind", "fact"),
                "title": args.get("title", ""),
                "body": args.get("body", ""),
                "tags": list(args.get("tags") or []),
                "entities": list(args.get("entities") or []),
                "active": True,
                "score": 0.95,
            }
            self.memories[mem_id] = rec
            return rec

        if name == "memory_recall":
            ns = args.get("namespace")
            tag = args.get("tag")
            query = (args.get("query") or "").lower()
            top_k = int(args.get("top_k", 10))
            matched = []
            for rec in self.memories.values():
                if not rec["active"]:
                    continue
                if ns and rec["namespace"] != ns:
                    continue
                if tag and tag not in rec["tags"]:
                    continue
                if query and query not in rec["body"].lower() and query not in rec["title"].lower():
                    continue
                matched.append(rec)
            return {"memories": matched[:top_k]}

        if name == "memory_invalidate":
            target = args.get("id")
            if target not in self.memories:
                raise KeyError(f"memory {target!r} not found")
            self.memories[target]["active"] = False
            for edge in self.edges.values():
                if edge.get("memory_id") == target:
                    edge["active"] = False
            return self.memories[target]

        if name == "memory_link":
            self._edge_seq += 1
            eid = f"edge_{self._edge_seq}"
            rec = {
                "id": eid,
                "namespace": args.get("namespace", "default"),
                "memory_id": args.get("memory_id", ""),
                "src_entity": args["src"].lower(),
                "src_label": args["src"],
                "relation": args["relation"],
                "dst_entity": args["dst"].lower(),
                "dst_label": args["dst"],
                "active": True,
            }
            self.edges[eid] = rec
            return rec

        if name == "memory_graph":
            ns = args.get("namespace")
            ent = (args.get("entity") or "").lower()
            matched_edges = []
            for e in self.edges.values():
                if not e["active"]:
                    continue
                if ns and e["namespace"] != ns:
                    continue
                if e["src_entity"] == ent or e["dst_entity"] == ent:
                    matched_edges.append(e)
            return {"entity": args.get("entity", ""), "edges": matched_edges}

        raise ValueError(f"unknown tool {name}")


def _make_handler(state: _MockTreeDBState):
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
            return

        def do_POST(self) -> None:  # noqa: N802
            length = int(self.headers.get("Content-Length", "0"))
            raw = self.rfile.read(length).decode("utf-8")
            req = json.loads(raw)
            method = req.get("method")
            req_id = req.get("id")

            if method == "initialize":
                resp = {
                    "jsonrpc": "2.0",
                    "id": req_id,
                    "result": {"protocolVersion": "2025-03-26", "serverInfo": {"name": "mock-treedb"}},
                }
            elif method == "tools/call":
                params = req.get("params") or {}
                try:
                    out = state.handle_tool(params["name"], params.get("arguments") or {})
                    resp = {
                        "jsonrpc": "2.0",
                        "id": req_id,
                        "result": {
                            "content": [{"type": "text", "text": json.dumps(out)}],
                        },
                    }
                except Exception as exc:  # noqa: BLE001
                    resp = {
                        "jsonrpc": "2.0",
                        "id": req_id,
                        "result": {
                            "isError": True,
                            "content": [{"type": "text", "text": str(exc)}],
                        },
                    }
            else:
                resp = {
                    "jsonrpc": "2.0",
                    "id": req_id,
                    "error": {"code": -32601, "message": f"method not found: {method}"},
                }

            payload = json.dumps(resp).encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Mcp-Session-Id", "sess-test-1")
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)

    return Handler


class TestTreeDBMem0Adapters(unittest.TestCase):
    def setUp(self) -> None:
        self.state = _MockTreeDBState()
        self.httpd = HTTPServer(("127.0.0.1", 0), _make_handler(self.state))
        host, port = self.httpd.server_address
        self.url = f"http://{host}:{port}/mcp"
        self.thread = threading.Thread(target=self.httpd.serve_forever, daemon=True)
        self.thread.start()

    def tearDown(self) -> None:
        self.httpd.shutdown()
        self.httpd.server_close()
        self.thread.join(timeout=2)

    def test_mcp_client_initialize_and_error(self) -> None:
        client = TreeDBMCPClient(url=self.url)
        info = client.initialize()
        self.assertEqual(info["serverInfo"]["name"], "mock-treedb")
        self.assertEqual(client._session_id, "sess-test-1")
        with self.assertRaises(TreeDBMCPError):
            client.call_tool("nonexistent_tool", {})

    def test_vector_store_crud_and_search(self) -> None:
        vs = TreeDBVectorStore(collection_name="app_mem", url=self.url)

        # insert
        ids = vs.insert(
            vectors=[[0.1, 0.2], [0.3, 0.4]],
            payloads=[
                {"data": "Alice prefers Go and TreeDB", "user_id": "alice"},
                {"data": "Bob reviews Rust PRs", "user_id": "bob"},
            ],
            ids=["ext-1", "ext-2"],
        )
        self.assertEqual(ids, ["ext-1", "ext-2"])

        # search with filter
        hits = vs.search(query="TreeDB", limit=5, filters={"user_id": "alice"})
        self.assertEqual(len(hits), 1)
        self.assertIsInstance(hits[0], OutputData)
        self.assertEqual(hits[0].id, "ext-1")
        self.assertEqual(hits[0].payload["data"], "Alice prefers Go and TreeDB")
        self.assertEqual(hits[0].payload["user_id"], "alice")

        # get
        got = vs.get("ext-2")
        self.assertIsNotNone(got)
        assert got is not None
        self.assertEqual(got.payload["data"], "Bob reviews Rust PRs")
        self.assertIsNone(vs.get("missing-id"))

        # update (supersedes prior version)
        updated = vs.update("ext-1", payload={"data": "Alice prefers Go 1.26 and TreeDB", "user_id": "alice"})
        self.assertEqual(updated.id, "ext-1")
        self.assertEqual(updated.payload["data"], "Alice prefers Go 1.26 and TreeDB")
        refetched = vs.get("ext-1")
        assert refetched is not None
        self.assertEqual(refetched.payload["data"], "Alice prefers Go 1.26 and TreeDB")

        # list
        all_items = vs.list(limit=10)
        self.assertEqual({item.id for item in all_items}, {"ext-1", "ext-2"})
        alice_only = vs.list(filters={"user_id": "alice"}, limit=10)
        self.assertEqual([item.id for item in alice_only], ["ext-1"])

        # delete
        self.assertTrue(vs.delete("ext-2"))
        remaining = vs.list(limit=10)
        self.assertEqual([item.id for item in remaining], ["ext-1"])

    def test_vector_store_custom_metadata_and_drain_delete_col(self) -> None:
        vs = TreeDBVectorStore(collection_name="meta_mem", url=self.url)
        vs.insert(
            vectors=[[0.1], [0.2]],
            payloads=[
                {"data": "hello world", "custom": "value", "priority": 7},
                {"data": "hello other", "custom": "other", "priority": 1},
            ],
            ids=["m1", "m2"],
        )
        got = vs.get("m1")
        self.assertIsNotNone(got)
        assert got is not None
        self.assertEqual(got.payload["data"], "hello world")
        self.assertEqual(got.payload["custom"], "value")
        self.assertEqual(got.payload["priority"], 7)

        filtered = vs.search(query="hello", limit=5, filters={"custom": "value"})
        self.assertEqual([h.id for h in filtered], ["m1"])

        # Drain > 100 memories in delete_col()
        bulk_vs = TreeDBVectorStore(collection_name="bulk_drain", url=self.url)
        bulk_vs.insert(
            vectors=[[0.0]] * 120,
            payloads=[{"data": f"item {i}"} for i in range(120)],
            ids=[f"b-{i}" for i in range(120)],
        )
        bulk_vs.delete_col()
        self.assertEqual(bulk_vs.list(limit=100), [])

        # Case-sensitive external IDs & collection switching isolation
        col_vs = TreeDBVectorStore(collection_name="col_a", url=self.url)
        col_vs.insert(vectors=[[0.1]], payloads=[{"data": "from A"}], ids=["Pref-A"])
        got_a = col_vs.get("Pref-A")
        self.assertIsNotNone(got_a)
        assert got_a is not None
        self.assertEqual(got_a.id, "Pref-A")
        col_vs.create_col("col_b")
        self.assertIsNone(col_vs.get("Pref-A"))
        col_vs.insert(vectors=[[0.2]], payloads=[{"data": "from B"}], ids=["Pref-A"])
        col_vs.create_col("col_a")
        got_a_after = col_vs.get("Pref-A")
        self.assertIsNotNone(got_a_after)
        assert got_a_after is not None
        self.assertEqual(got_a_after.payload["data"], "from A")

    def test_graph_store_add_search_get_all_delete_all(self) -> None:
        gs = TreeDBGraphStore(url=self.url, namespace="team_graph")

        # add triples + text note
        res = gs.add(
            [
                {"source": "Alice", "relationship": "maintains", "destination": "TreeDB"},
                {"source": "Alice", "relationship": "collaborates_with", "destination": "Bob"},
            ],
            filters={"user_id": "u1"},
        )
        self.assertEqual(len(res["added_entities"]), 2)
        self.assertEqual(len(res["edges"]), 2)

        # Retain a note in the same scoped namespace so delete_all verifies invalidation.
        gs.add("Alice leads TreeDB architecture", filters={"user_id": "u1"})

        # search
        edges = gs.search("Alice", filters={"user_id": "u1"})
        self.assertEqual(len(edges), 2)
        triples = {(e["source"], e["relationship"], e["destination"]) for e in edges}
        self.assertIn(("Alice", "maintains", "TreeDB"), triples)
        self.assertIn(("Alice", "collaborates_with", "Bob"), triples)

        # get_all from a fresh adapter instance (simulating process restart)
        fresh_gs = TreeDBGraphStore(url=self.url, namespace="team_graph")
        all_edges = fresh_gs.get_all(filters={"user_id": "u1"})
        self.assertEqual(len(all_edges), 2)

        # delete_all cascades to persisted edges
        del_res = fresh_gs.delete_all(filters={"user_id": "u1"})
        self.assertEqual(del_res["deleted"], 3)
        self.assertEqual(del_res["namespace"], "team_graph:user_id=u1")
        self.assertEqual(fresh_gs.get_all(filters={"user_id": "u1"}), [])
        self.assertEqual(fresh_gs.search("Alice", filters={"user_id": "u1"}), [])


if __name__ == "__main__":
    unittest.main()
