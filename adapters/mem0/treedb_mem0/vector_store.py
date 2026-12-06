"""mem0 VectorStoreBase adapter backed by TreeDB's native HNSW/SQ8 vector gateway."""

from __future__ import annotations

import urllib.parse
import uuid
from dataclasses import dataclass
from typing import Any, Dict, List, Optional, Sequence, Tuple

from .client import TreeDBMem0Client, TreeDBMem0Error


@dataclass
class OutputData:
    """mem0-compatible vector store result item."""

    id: Optional[str]
    score: Optional[float]
    payload: Optional[Dict[str, Any]]


def _quote(seg: str) -> str:
    return urllib.parse.quote(str(seg), safe="")


class TreeDBVectorStore:
    """Drop-in mem0 VectorStoreBase implementation backed by TreeDB.

    Works standalone with zero external dependencies, and can be registered
    into ``mem0ai`` via :func:`register_with_mem0`.
    """

    def __init__(
        self,
        collection_name: str = "mem0",
        url: str = "http://127.0.0.1:7338",
        embedding_model_dims: int = 1536,
        metric: str = "cosine",
        timeout: float = 30.0,
        client: Optional[TreeDBMem0Client] = None,
        auto_create: bool = True,
    ) -> None:
        self.collection_name = collection_name
        self.embedding_model_dims = int(embedding_model_dims)
        self.metric = metric
        self.client = client or TreeDBMem0Client(url=url, timeout=timeout)
        self._owns_client = client is None
        if auto_create and self.embedding_model_dims > 0:
            self.create_col(
                name=self.collection_name,
                vector_size=self.embedding_model_dims,
                distance=self.metric,
            )

    def close(self) -> None:
        if self._owns_client:
            self.client.close()

    def create_col(
        self,
        name: Optional[str] = None,
        vector_size: Optional[int] = None,
        distance: Optional[str] = None,
    ) -> Dict[str, Any]:
        col_name = name or self.collection_name
        dims = int(vector_size if vector_size is not None else self.embedding_model_dims)
        metric = distance or self.metric or "cosine"
        return self.client.request(
            "POST",
            "/api/v1/mem0/collections",
            {
                "name": col_name,
                "vector_size": dims,
                "metric": metric,
            },
        )

    def insert(
        self,
        vectors: Sequence[Sequence[float]],
        payloads: Optional[Sequence[Optional[Dict[str, Any]]]] = None,
        ids: Optional[Sequence[Any]] = None,
    ) -> List[str]:
        if not vectors:
            return []
        n = len(vectors)
        points = []
        for i in range(n):
            pid = str(ids[i]) if ids is not None and i < len(ids) and ids[i] is not None else uuid.uuid4().hex
            pl = dict(payloads[i]) if payloads is not None and i < len(payloads) and payloads[i] is not None else {}
            vec = [float(x) for x in vectors[i]]
            points.append({"id": pid, "vector": vec, "payload": pl})

        resp = self.client.request(
            "POST",
            f"/api/v1/mem0/collections/{_quote(self.collection_name)}/upsert",
            {"points": points},
        )
        return list(resp.get("ids") or [p["id"] for p in points])

    def search(
        self,
        query: Any,
        vectors: Optional[Sequence[float]] = None,
        limit: int = 5,
        filters: Optional[Dict[str, Any]] = None,
    ) -> List[OutputData]:
        """Search nearest vectors.

        Supports both mem0 signatures:
        - ``search(query_text, vectors=[...], limit=5, filters=...)``
        - ``search(vectors=[...], limit=5, filters=...)`` (positional vector as first arg)
        """
        vec = vectors
        if vec is None:
            if isinstance(query, (list, tuple)):
                vec = query
            else:
                raise ValueError("TreeDBVectorStore.search requires a numeric vector")
        body: Dict[str, Any] = {
            "vector": [float(x) for x in vec],
            "limit": int(limit),
        }
        if filters:
            body["filters"] = filters
        resp = self.client.request(
            "POST",
            f"/api/v1/mem0/collections/{_quote(self.collection_name)}/search",
            body,
        )
        out: List[OutputData] = []
        for item in resp.get("results") or []:
            score = item.get("score")
            out.append(
                OutputData(
                    id=item.get("id"),
                    score=float(score) if score is not None else None,
                    payload=item.get("payload") or {},
                )
            )
        return out

    def delete(self, vector_id: Any) -> bool:
        resp = self.client.request(
            "DELETE",
            f"/api/v1/mem0/collections/{_quote(self.collection_name)}/points/{_quote(str(vector_id))}",
        )
        return bool(resp.get("deleted", False))

    def update(
        self,
        vector_id: Any,
        vector: Optional[Sequence[float]] = None,
        payload: Optional[Dict[str, Any]] = None,
    ) -> OutputData:
        body: Dict[str, Any] = {}
        if vector is not None:
            body["vector"] = [float(x) for x in vector]
        if payload is not None:
            body["payload"] = payload
        resp = self.client.request(
            "PUT",
            f"/api/v1/mem0/collections/{_quote(self.collection_name)}/points/{_quote(str(vector_id))}",
            body,
        )
        return OutputData(
            id=resp.get("id"),
            score=None,
            payload=resp.get("payload") or {},
        )

    def get(self, vector_id: Any) -> Optional[OutputData]:
        try:
            resp = self.client.request(
                "GET",
                f"/api/v1/mem0/collections/{_quote(self.collection_name)}/points/{_quote(str(vector_id))}",
            )
        except TreeDBMem0Error as exc:
            if exc.status == 404:
                return None
            raise
        return OutputData(
            id=resp.get("id"),
            score=None,
            payload=resp.get("payload") or {},
        )

    def list_cols(self) -> List[str]:
        resp = self.client.request("GET", "/api/v1/mem0/collections")
        return list(resp.get("collections") or [])

    def delete_col(self, name: Optional[str] = None) -> bool:
        col_name = name or self.collection_name
        resp = self.client.request(
            "DELETE", f"/api/v1/mem0/collections/{_quote(col_name)}"
        )
        return bool(resp.get("deleted", False))

    def col_info(self, name: Optional[str] = None) -> Dict[str, Any]:
        col_name = name or self.collection_name
        return self.client.request(
            "GET", f"/api/v1/mem0/collections/{_quote(col_name)}"
        )

    def list(
        self,
        filters: Optional[Dict[str, Any]] = None,
        limit: Optional[int] = None,
    ) -> Tuple[List[OutputData], None]:
        body: Dict[str, Any] = {}
        if filters:
            body["filters"] = filters
        if limit is not None:
            body["limit"] = int(limit)
        resp = self.client.request(
            "POST",
            f"/api/v1/mem0/collections/{_quote(self.collection_name)}/list",
            body,
        )
        items = [
            OutputData(
                id=item.get("id"),
                score=None,
                payload=item.get("payload") or {},
            )
            for item in (resp.get("results") or [])
        ]
        # mem0 VectorStoreBase.list() returns a 1-element list/tuple wrapping results
        return (items, None)

    def reset(self) -> Dict[str, Any]:
        return self.client.request(
            "POST",
            f"/api/v1/mem0/collections/{_quote(self.collection_name)}/reset",
        )


def register_with_mem0(provider_name: str = "treedb") -> bool:
    """Register TreeDBVectorStore in mem0's VectorStoreFactory if mem0ai is installed.

    Returns True if registered into mem0, False if mem0ai is not installed.
    """
    try:
        from mem0.utils.factory import VectorStoreFactory  # type: ignore
    except ImportError:
        return False

    class_path = f"{TreeDBVectorStore.__module__}.{TreeDBVectorStore.__qualname__}"
    if hasattr(VectorStoreFactory, "provider_to_class"):
        VectorStoreFactory.provider_to_class[provider_name] = class_path
        return True
    return False
