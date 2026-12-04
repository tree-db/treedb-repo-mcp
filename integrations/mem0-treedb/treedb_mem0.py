"""Pure-stdlib Mem0 VectorStore and GraphStore adapters backed by TreeDB MCP.

Zero third-party dependencies are required: all communication uses Python's
standard library (``urllib.request`` + ``json``) against TreeDB's Streamable
HTTP MCP endpoint (``POST /mcp`` JSON-RPC 2.0), e.g. started via::

    treedb-repo-mcp memory-serve --http 127.0.0.1:7338
"""

from __future__ import annotations

from dataclasses import dataclass
import itertools
import json
from typing import Any, Dict, Iterable, List, Optional, Sequence, Tuple, Union
import urllib.error
import urllib.parse
import urllib.request
import uuid

__all__ = [
    "OutputData",
    "TreeDBMCPError",
    "TreeDBMCPClient",
    "TreeDBVectorStore",
    "TreeDBGraphStore",
]


class TreeDBMCPError(RuntimeError):
    """Raised when a TreeDB MCP JSON-RPC or tool invocation fails."""

    def __init__(self, message: str, code: Optional[int] = None, raw: Any = None) -> None:
        super().__init__(message)
        self.code = code
        self.raw = raw


@dataclass
class OutputData:
    """Mem0-compatible search/get/list record."""

    id: str
    score: Optional[float] = None
    payload: Optional[Dict[str, Any]] = None


class TreeDBMCPClient:
    """Minimal stdlib-only Streamable HTTP MCP (JSON-RPC 2.0) client."""

    def __init__(
        self,
        url: str = "http://127.0.0.1:7338/mcp",
        timeout: float = 30.0,
        api_key: Optional[str] = None,
        headers: Optional[Dict[str, str]] = None,
    ) -> None:
        self.url = url.rstrip("/") if not url.endswith("/mcp") else url
        self.timeout = timeout
        self.api_key = api_key
        self._extra_headers = dict(headers or {})
        self._session_id: Optional[str] = None
        self._id_counter = itertools.count(1)

    def _rpc(self, method: str, params: Optional[Dict[str, Any]] = None) -> Any:
        req_id = next(self._id_counter)
        body: Dict[str, Any] = {
            "jsonrpc": "2.0",
            "id": req_id,
            "method": method,
        }
        if params is not None:
            body["params"] = params

        raw_req = json.dumps(body, separators=(",", ":")).encode("utf-8")
        req_headers = {
            "Content-Type": "application/json",
            "Accept": "application/json, text/event-stream",
        }
        req_headers.update(self._extra_headers)
        if self.api_key:
            req_headers["Authorization"] = f"Bearer {self.api_key}"
        if self._session_id:
            req_headers["Mcp-Session-Id"] = self._session_id

        req = urllib.request.Request(self.url, data=raw_req, headers=req_headers, method="POST")
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                session_hdr = resp.headers.get("Mcp-Session-Id")
                if session_hdr:
                    self._session_id = session_hdr
                content_type = (resp.headers.get("Content-Type") or "").lower()
                raw_resp = resp.read().decode("utf-8", errors="replace")
        except urllib.error.HTTPError as exc:
            err_body = exc.read().decode("utf-8", errors="replace")
            raise TreeDBMCPError(
                f"HTTP {exc.code} from {self.url}: {err_body}",
                code=exc.code,
                raw=err_body,
            ) from exc
        except urllib.error.URLError as exc:
            raise TreeDBMCPError(f"Failed to connect to {self.url}: {exc.reason}") from exc

        envelope = self._parse_rpc_envelope(raw_resp, content_type)
        if "error" in envelope and envelope["error"] is not None:
            err = envelope["error"]
            msg = err.get("message", str(err)) if isinstance(err, dict) else str(err)
            code = err.get("code") if isinstance(err, dict) else None
            raise TreeDBMCPError(f"JSON-RPC error ({code}): {msg}", code=code, raw=err)
        return envelope.get("result")

    @staticmethod
    def _parse_rpc_envelope(raw_resp: str, content_type: str) -> Dict[str, Any]:
        text = raw_resp.strip()
        if not text:
            return {}
        if "text/event-stream" in content_type or text.startswith("event:") or text.startswith("data:"):
            last_payload: Optional[Dict[str, Any]] = None
            for line in text.splitlines():
                line = line.strip()
                if line.startswith("data:"):
                    payload_str = line[5:].strip()
                    if not payload_str or payload_str == "[DONE]":
                        continue
                    try:
                        parsed = json.loads(payload_str)
                        if isinstance(parsed, dict):
                            last_payload = parsed
                    except json.JSONDecodeError:
                        continue
            if last_payload is not None:
                return last_payload
        try:
            parsed = json.loads(text)
        except json.JSONDecodeError as exc:
            raise TreeDBMCPError(f"Invalid JSON response from TreeDB MCP: {text[:200]}") from exc
        if not isinstance(parsed, dict):
            raise TreeDBMCPError(f"Expected JSON object envelope, got {type(parsed).__name__}")
        return parsed

    def initialize(self, client_name: str = "mem0-treedb", client_version: str = "0.1.0") -> Dict[str, Any]:
        """Perform an MCP initialize handshake."""
        result = self._rpc(
            "initialize",
            {
                "protocolVersion": "2025-03-26",
                "clientInfo": {"name": client_name, "version": client_version},
                "capabilities": {},
            },
        )
        return result if isinstance(result, dict) else {}

    def call_tool(self, name: str, arguments: Optional[Dict[str, Any]] = None) -> Any:
        """Invoke an MCP tool via ``tools/call`` and decode its text JSON payload."""
        result = self._rpc(
            "tools/call",
            {"name": name, "arguments": arguments or {}},
        )
        if not isinstance(result, dict):
            return result
        content = result.get("content") or []
        text_parts: List[str] = []
        for item in content:
            if isinstance(item, dict) and item.get("type") == "text":
                text_parts.append(str(item.get("text", "")))
        joined = "\n".join(text_parts).strip()
        if result.get("isError"):
            raise TreeDBMCPError(f"MCP tool {name!r} failed: {joined}", raw=result)
        if not joined:
            return {}
        # Decode the primary JSON content block separately so piggybacked
        # coordination notices in subsequent text blocks do not break JSON parsing.
        for part in text_parts:
            part_stripped = part.strip()
            if not part_stripped:
                continue
            try:
                return json.loads(part_stripped)
            except json.JSONDecodeError:
                continue
        try:
            return json.loads(joined)
        except json.JSONDecodeError:
            return joined


_PAYLOAD_MARKER = "\n<!-- mem0_payload:"
_PAYLOAD_MARKER_END = " -->"


def _payload_to_body(payload: Dict[str, Any], external_id: Optional[str] = None) -> str:
    text = ""
    for key in ("data", "memory", "text", "body", "content"):
        val = payload.get(key)
        if isinstance(val, str) and val.strip():
            text = val.strip()
            break
    if not text:
        text = json.dumps(payload, sort_keys=True, separators=(",", ":"))
    meta_copy = {
        k: v
        for k, v in payload.items()
        if k not in ("treedb_id", "namespace")
    }
    if external_id:
        meta_copy["_mem0_id"] = external_id
    if meta_copy:
        encoded = json.dumps(meta_copy, sort_keys=True, separators=(",", ":"))
        return f"{text}{_PAYLOAD_MARKER}{encoded}{_PAYLOAD_MARKER_END}"
    return text


def _payload_to_tags(payload: Dict[str, Any], external_id: Optional[str] = None) -> List[str]:
    tags: List[str] = []
    if external_id:
        tags.append(f"mem0_id:{external_id.lower()}")
    for key in ("user_id", "agent_id", "run_id", "category"):
        val = payload.get(key)
        if val is not None and str(val).strip():
            tags.append(f"{key}:{str(val).strip()}")
    extra_tags = payload.get("tags")
    if isinstance(extra_tags, (list, tuple)):
        for t in extra_tags:
            s = str(t).strip()
            if s:
                tags.append(s)
    # Preserve order while deduplicating.
    seen = set()
    deduped: List[str] = []
    for t in tags:
        if t not in seen:
            seen.add(t)
            deduped.append(t)
    return deduped


def _memory_view_to_output(mem: Dict[str, Any]) -> OutputData:
    tags = mem.get("tags") or []
    ext_id: Optional[str] = None
    metadata: Dict[str, Any] = {}
    user_tags: List[str] = []
    for t in tags:
        ts = str(t)
        if ts.startswith("mem0_id:"):
            ext_id = ts[len("mem0_id:"):]
        elif ":" in ts:
            k, v = ts.split(":", 1)
            if k in ("user_id", "agent_id", "run_id", "category"):
                metadata[k] = v
            else:
                user_tags.append(ts)
        else:
            user_tags.append(ts)

    raw_body = str(mem.get("body", ""))
    embedded_payload: Dict[str, Any] = {}
    body_text = raw_body
    marker_idx = raw_body.rfind(_PAYLOAD_MARKER)
    if marker_idx >= 0 and raw_body.endswith(_PAYLOAD_MARKER_END):
        json_part = raw_body[marker_idx + len(_PAYLOAD_MARKER) : -len(_PAYLOAD_MARKER_END)]
        try:
            decoded = json.loads(json_part)
            if isinstance(decoded, dict):
                embedded_payload = decoded
                body_text = raw_body[:marker_idx]
        except json.JSONDecodeError:
            pass

    exact_ext_id = embedded_payload.pop("_mem0_id", None)
    if isinstance(exact_ext_id, str) and exact_ext_id:
        ext_id = exact_ext_id

    payload: Dict[str, Any] = dict(embedded_payload)
    payload["data"] = embedded_payload.get("data", body_text)
    payload["treedb_id"] = mem.get("id", "")
    payload["namespace"] = mem.get("namespace", "")
    payload["kind"] = mem.get("kind", payload.get("kind", "fact"))
    if mem.get("title") and "title" not in payload:
        payload["title"] = mem["title"]
    if mem.get("created_at"):
        payload["created_at"] = mem["created_at"]
    if mem.get("updated_at"):
        payload["updated_at"] = mem["updated_at"]
    if user_tags and "tags" not in payload:
        payload["tags"] = user_tags
    for k, v in metadata.items():
        payload.setdefault(k, v)

    score = mem.get("score")
    return OutputData(
        id=ext_id or str(mem.get("id", "")),
        score=float(score) if isinstance(score, (int, float)) else None,
        payload=payload,
    )


def _matches_filters(payload: Optional[Dict[str, Any]], filters: Optional[Dict[str, Any]]) -> bool:
    if not filters:
        return True
    if not payload:
        return False
    for k, expected in filters.items():
        if expected is None:
            continue
        actual = payload.get(k)
        if actual != expected and str(actual) != str(expected):
            return False
    return True


def _scoped_namespace(base: str, filters: Optional[Dict[str, Any]]) -> str:
    if not filters:
        return base
    parts = [urllib.parse.quote(base, safe="")]
    for k in ("user_id", "agent_id", "run_id"):
        v = filters.get(k)
        if v is not None and str(v).strip():
            parts.append(f"{k}={urllib.parse.quote(str(v).strip(), safe='')}")
    return ":".join(parts)


class TreeDBVectorStore:
    """Mem0-compatible VectorStore adapter backed by TreeDB MCP memory tools.

    Maps Mem0's vector-store operations onto TreeDB's ``memory_retain``,
    ``memory_recall``, and ``memory_invalidate`` MCP tools over Streamable HTTP.
    TreeDB handles hybrid BM25F + vector indexing natively inside the server.
    """

    def __init__(
        self,
        collection_name: str = "mem0",
        url: str = "http://127.0.0.1:7338/mcp",
        namespace: Optional[str] = None,
        timeout: float = 30.0,
        api_key: Optional[str] = None,
        repo: Optional[str] = None,
        client: Optional[TreeDBMCPClient] = None,
    ) -> None:
        self.collection_name = collection_name
        self.namespace = namespace or collection_name
        self.repo = repo
        self.client = client or TreeDBMCPClient(url=url, timeout=timeout, api_key=api_key)

    def _base_args(self) -> Dict[str, Any]:
        args: Dict[str, Any] = {"namespace": self.namespace}
        if self.repo:
            args["repo"] = self.repo
        return args

    def create_col(self, name: str, vector_size: int = 0, distance: str = "cosine") -> None:
        """Select the target namespace (TreeDB creates namespaces lazily)."""
        self.collection_name = name
        self.namespace = name

    def insert(
        self,
        vectors: Sequence[Any],
        payloads: Optional[Sequence[Dict[str, Any]]] = None,
        ids: Optional[Sequence[str]] = None,
    ) -> List[str]:
        """Insert one or more memories into TreeDB via ``memory_retain``."""
        count = max(len(vectors), len(payloads or ()), len(ids or ()))
        inserted_ids: List[str] = []
        for idx in range(count):
            payload = dict(payloads[idx]) if payloads and idx < len(payloads) and payloads[idx] else {}
            ext_id = (
                str(ids[idx])
                if ids and idx < len(ids) and ids[idx]
                else f"mem0-{uuid.uuid4().hex}"
            )
            args = self._base_args()
            args["kind"] = str(payload.get("kind") or "fact")
            args["body"] = _payload_to_body(payload, external_id=ext_id)
            title = payload.get("title") or ext_id
            if title:
                args["title"] = str(title)
            tags = _payload_to_tags(payload, external_id=ext_id)
            if tags:
                args["tags"] = tags
            entities = payload.get("entities")
            if isinstance(entities, list) and entities:
                args["entities"] = [str(e) for e in entities]

            res = self.client.call_tool("memory_retain", args)
            treedb_id = str(res.get("id", "")) if isinstance(res, dict) else ""
            public_id = ext_id or treedb_id
            inserted_ids.append(public_id)
        return inserted_ids

    def search(
        self,
        query: str,
        vectors: Any = None,
        limit: int = 5,
        filters: Optional[Dict[str, Any]] = None,
    ) -> List[OutputData]:
        """Search memories via TreeDB's hybrid ``memory_recall``."""
        args = self._base_args()
        if query:
            args["query"] = query
        active_filters = {k: v for k, v in (filters or {}).items() if v is not None}
        needs_overfetch = len(active_filters) > 1 or any(
            k not in ("user_id", "agent_id", "run_id", "category") for k in active_filters
        )
        args["top_k"] = min(100, max(int(limit) * 4, 20)) if needs_overfetch else max(1, int(limit))
        if filters:
            for k in ("user_id", "agent_id", "run_id", "category"):
                if filters.get(k):
                    args["tag"] = f"{k}:{filters[k]}"
                    break

        res = self.client.call_tool("memory_recall", args)
        memories = res.get("memories", []) if isinstance(res, dict) else []
        out: List[OutputData] = []
        for mem in memories:
            if not isinstance(mem, dict):
                continue
            item = _memory_view_to_output(mem)
            if _matches_filters(item.payload, filters):
                out.append(item)
                if len(out) >= limit:
                    break
        return out

    def get(self, vector_id: str) -> Optional[OutputData]:
        """Fetch a single memory by external Mem0 ID or native TreeDB ID."""
        args = self._base_args()
        args["tag"] = f"mem0_id:{vector_id.lower()}"
        args["top_k"] = 20
        res = self.client.call_tool("memory_recall", args)
        memories = res.get("memories", []) if isinstance(res, dict) else []
        for mem in memories:
            if not isinstance(mem, dict):
                continue
            item = _memory_view_to_output(mem)
            if item.id == vector_id or mem.get("id") == vector_id:
                return item

        # Fallback: scan namespace without tag filter for native TreeDB IDs.
        fallback_args = self._base_args()
        fallback_args["top_k"] = 100
        res = self.client.call_tool("memory_recall", fallback_args)
        memories = res.get("memories", []) if isinstance(res, dict) else []
        for mem in memories:
            if not isinstance(mem, dict):
                continue
            item = _memory_view_to_output(mem)
            if item.id == vector_id or mem.get("id") == vector_id:
                return item
        return None

    def update(
        self,
        vector_id: str,
        vector: Any = None,
        payload: Optional[Dict[str, Any]] = None,
    ) -> OutputData:
        """Update a memory by creating a superseding version via ``memory_retain``."""
        payload_dict = dict(payload or {})
        treedb_id = ""
        existing = self.get(vector_id)
        if existing and existing.payload:
            treedb_id = str(existing.payload.get("treedb_id") or "")

        args = self._base_args()
        args["kind"] = str(payload_dict.get("kind") or "fact")
        args["body"] = _payload_to_body(payload_dict, external_id=vector_id)
        args["title"] = str(payload_dict.get("title") or vector_id)
        args["tags"] = _payload_to_tags(payload_dict, external_id=vector_id)
        if treedb_id:
            args["supersedes_id"] = treedb_id

        res = self.client.call_tool("memory_retain", args)
        if isinstance(res, dict):
            return _memory_view_to_output(res)
        return OutputData(id=vector_id, payload=payload_dict)

    def delete(self, vector_id: str) -> bool:
        """Soft-delete (invalidate) a memory scoped to this collection via ``memory_invalidate``."""
        existing = self.get(vector_id)
        if not existing or not existing.payload:
            return False
        treedb_id = str(existing.payload.get("treedb_id") or "")
        if not treedb_id:
            return False
        args: Dict[str, Any] = {
            "id": treedb_id,
            "reason": "deleted via mem0-treedb adapter",
        }
        if self.repo:
            args["repo"] = self.repo
        self.client.call_tool("memory_invalidate", args)
        return True

    def list(
        self,
        filters: Optional[Dict[str, Any]] = None,
        limit: int = 100,
    ) -> List[OutputData]:
        """List active memories in this namespace with optional metadata filters."""
        args = self._base_args()
        active_filters = {k: v for k, v in (filters or {}).items() if v is not None}
        needs_overfetch = len(active_filters) > 1 or any(
            k not in ("user_id", "agent_id", "run_id", "category") for k in active_filters
        )
        args["top_k"] = min(100, max(int(limit) * 4, 20)) if needs_overfetch else max(1, int(limit))
        if filters:
            for k in ("user_id", "agent_id", "run_id", "category"):
                if filters.get(k):
                    args["tag"] = f"{k}:{filters[k]}"
                    break
        res = self.client.call_tool("memory_recall", args)
        memories = res.get("memories", []) if isinstance(res, dict) else []
        out: List[OutputData] = []
        for mem in memories:
            if not isinstance(mem, dict):
                continue
            item = _memory_view_to_output(mem)
            if _matches_filters(item.payload, filters):
                out.append(item)
                if len(out) >= limit:
                    break
        return out

    def list_cols(self) -> List[str]:
        return [self.collection_name]

    def col_info(self) -> Dict[str, Any]:
        return {"name": self.collection_name, "namespace": self.namespace}

    def delete_col(self) -> None:
        seen_ids: set = set()
        for _ in range(1000):
            batch = self.list(limit=100)
            if not batch:
                break
            progressed = False
            for item in batch:
                if item.id in seen_ids:
                    continue
                seen_ids.add(item.id)
                self.delete(item.id)
                progressed = True
            if not progressed:
                break

    def reset(self) -> None:
        self.delete_col()


class TreeDBGraphStore:
    """Mem0-compatible GraphStore adapter backed by TreeDB ``memory_link`` + ``memory_graph``."""

    def __init__(
        self,
        url: str = "http://127.0.0.1:7338/mcp",
        namespace: str = "mem0_graph",
        timeout: float = 30.0,
        api_key: Optional[str] = None,
        repo: Optional[str] = None,
        client: Optional[TreeDBMCPClient] = None,
    ) -> None:
        self.namespace = namespace
        self.repo = repo
        self.client = client or TreeDBMCPClient(url=url, timeout=timeout, api_key=api_key)

    @staticmethod
    def _extract_relation(item: Dict[str, Any]) -> Optional[Tuple[str, str, str]]:
        src = item.get("source") or item.get("src") or item.get("from")
        rel = item.get("relationship") or item.get("relation") or item.get("relationType")
        dst = item.get("destination") or item.get("dst") or item.get("to") or item.get("target")
        if src and rel and dst:
            return (str(src).strip(), str(rel).strip(), str(dst).strip())
        return None

    def add(
        self,
        data: Union[str, Dict[str, Any], Iterable[Dict[str, Any]]],
        filters: Optional[Dict[str, Any]] = None,
    ) -> Dict[str, Any]:
        """Add entity-relation triples via ``memory_link`` (or retain a graph note for text)."""
        ns = _scoped_namespace(self.namespace, filters)
        relations: List[Tuple[str, str, str]] = []
        if isinstance(data, dict):
            triple = self._extract_relation(data)
            if triple:
                relations.append(triple)
        elif isinstance(data, str):
            # Retain a lightweight semantic memory in this graph namespace.
            args: Dict[str, Any] = {
                "namespace": ns,
                "kind": "fact",
                "body": data,
            }
            if self.repo:
                args["repo"] = self.repo
            self.client.call_tool("memory_retain", args)
            return {"added_entities": [], "edges": []}
        else:
            for item in data:
                if isinstance(item, dict):
                    triple = self._extract_relation(item)
                    if triple:
                        relations.append(triple)

        added_entities: List[Dict[str, str]] = []
        edges: List[Dict[str, Any]] = []

        for src, rel, dst in relations:
            mem_args: Dict[str, Any] = {
                "namespace": ns,
                "kind": "fact",
                "title": f"{src} {rel} {dst}",
                "body": f"{src} --[{rel}]--> {dst}",
                "entities": [src, dst],
                "tags": ["mem0_graph_triple"],
            }
            if self.repo:
                mem_args["repo"] = self.repo
            mem_res = self.client.call_tool("memory_retain", mem_args)
            memory_id = str(mem_res.get("id", "")) if isinstance(mem_res, dict) else ""

            link_args: Dict[str, Any] = {
                "namespace": ns,
                "src": src,
                "relation": rel,
                "dst": dst,
            }
            if memory_id:
                link_args["memory_id"] = memory_id
            if self.repo:
                link_args["repo"] = self.repo
            edge = self.client.call_tool("memory_link", link_args)
            added_entities.append({"source": src, "relationship": rel, "destination": dst})
            if isinstance(edge, dict):
                edges.append(edge)

        return {"added_entities": added_entities, "edges": edges}

    def search(
        self,
        query: str,
        filters: Optional[Dict[str, Any]] = None,
        limit: int = 100,
        hops: int = 1,
    ) -> List[Dict[str, Any]]:
        """Query 1-2 hop graph relations around ``query`` via ``memory_graph``."""
        ns = _scoped_namespace(self.namespace, filters)
        args: Dict[str, Any] = {
            "entity": query,
            "namespace": ns,
            "hops": max(1, min(2, int(hops))),
            "max_edges": max(1, int(limit)),
        }
        if self.repo:
            args["repo"] = self.repo
        res = self.client.call_tool("memory_graph", args)
        raw_edges = res.get("edges", []) if isinstance(res, dict) else []
        out: List[Dict[str, Any]] = []
        for e in raw_edges:
            if not isinstance(e, dict):
                continue
            # Exclude internal auto-generated memory:<id> --mentions--> entity edges.
            if (
                str(e.get("relation", "")) == "mentions"
                and str(e.get("src_entity", "")).startswith("memory:")
            ):
                continue
            out.append(
                {
                    "source": e.get("src_label") or e.get("src_entity", ""),
                    "relationship": e.get("relation", ""),
                    "destination": e.get("dst_label") or e.get("dst_entity", ""),
                }
            )
            if len(out) >= limit:
                break
        return out

    def get_all(
        self,
        filters: Optional[Dict[str, Any]] = None,
        limit: int = 100,
    ) -> List[Dict[str, Any]]:
        """Return all active graph relations in the scoped namespace discovered natively from TreeDB."""
        ns = _scoped_namespace(self.namespace, filters)
        entities: set = set()

        recall_args: Dict[str, Any] = {
            "namespace": ns,
            "tag": "mem0_graph_triple",
            "top_k": 100,
        }
        if self.repo:
            recall_args["repo"] = self.repo
        rec = self.client.call_tool("memory_recall", recall_args)
        for mem in (rec.get("memories", []) if isinstance(rec, dict) else []):
            if isinstance(mem, dict):
                for ent in mem.get("entities") or []:
                    entities.add(str(ent))

        seen_triples = set()
        results: List[Dict[str, Any]] = []
        for ent in sorted(entities):
            for rel in self.search(ent, filters=filters, limit=limit, hops=1):
                key = (rel["source"], rel["relationship"], rel["destination"])
                if key not in seen_triples:
                    seen_triples.add(key)
                    results.append(rel)
                    if len(results) >= limit:
                        return results
        return results

    def delete_all(self, filters: Optional[Dict[str, Any]] = None) -> Dict[str, Any]:
        """Drain and invalidate all memories (cascading attached memory_edges) in the scoped namespace."""
        ns = _scoped_namespace(self.namespace, filters)
        deleted = 0
        seen_ids: set = set()
        for _ in range(1000):
            recall_args: Dict[str, Any] = {"namespace": ns, "top_k": 100}
            if self.repo:
                recall_args["repo"] = self.repo
            rec = self.client.call_tool("memory_recall", recall_args)
            memories = rec.get("memories", []) if isinstance(rec, dict) else []
            if not memories:
                break
            progressed = False
            for mem in memories:
                if not isinstance(mem, dict) or not mem.get("id"):
                    continue
                mid = str(mem["id"])
                if mid in seen_ids:
                    continue
                seen_ids.add(mid)
                inv_args: Dict[str, Any] = {
                    "id": mid,
                    "reason": "graph delete_all via mem0-treedb adapter",
                }
                if self.repo:
                    inv_args["repo"] = self.repo
                self.client.call_tool("memory_invalidate", inv_args)
                deleted += 1
                progressed = True
            if not progressed:
                break
        return {"deleted": deleted, "namespace": ns}
