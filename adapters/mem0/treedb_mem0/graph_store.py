"""mem0 Graph Store adapter backed by TreeDB's native indexed mem0_graph_edges collection."""

from __future__ import annotations

from typing import Any, Dict, List, Optional, Sequence

from .client import TreeDBMem0Client


class TreeDBGraphStore:
    """Drop-in mem0 graph store implementation over the same TreeDB HTTP server.

    Implements ``add``, ``search``, ``get_all``, and ``delete_all`` backed by
    TreeDB's native secondary-indexed ``mem0_graph_edges`` collection.
    """

    def __init__(
        self,
        url: str = "http://127.0.0.1:7338",
        timeout: float = 30.0,
        client: Optional[TreeDBMem0Client] = None,
    ) -> None:
        self.client = client or TreeDBMem0Client(url=url, timeout=timeout)
        self._owns_client = client is None

    def close(self) -> None:
        if self._owns_client:
            self.client.close()

    def add(
        self,
        relations: Sequence[Dict[str, Any]],
        filters: Optional[Dict[str, Any]] = None,
    ) -> Dict[str, Any]:
        """Upsert directed relations into TreeDB."""
        normalized = []
        for rel in relations:
            entry: Dict[str, Any] = {
                "source": str(rel.get("source", "")),
                "relationship": str(rel.get("relationship", "")),
                "destination": str(rel.get("destination", "")),
            }
            if rel.get("source_type"):
                entry["source_type"] = str(rel["source_type"])
            if rel.get("destination_type"):
                entry["destination_type"] = str(rel["destination_type"])
            normalized.append(entry)

        body: Dict[str, Any] = {"relations": normalized}
        if filters:
            body["filters"] = filters
        return self.client.request("POST", "/api/v1/mem0/graph/add", body)

    def search(
        self,
        query: str = "",
        filters: Optional[Dict[str, Any]] = None,
        limit: int = 100,
        entities: Optional[Sequence[str]] = None,
    ) -> List[Dict[str, Any]]:
        """Search graph relations by entity names (native index) or query text."""
        body: Dict[str, Any] = {"limit": int(limit)}
        if query:
            body["query"] = str(query)
        if filters:
            body["filters"] = filters
        if entities:
            body["entities"] = [str(e) for e in entities]
        resp = self.client.request("POST", "/api/v1/mem0/graph/search", body)
        return list(resp.get("relations") or [])

    def get_all(
        self,
        filters: Optional[Dict[str, Any]] = None,
        limit: int = 100,
    ) -> List[Dict[str, Any]]:
        """Return all graph relations matching filters."""
        body: Dict[str, Any] = {"limit": int(limit)}
        if filters:
            body["filters"] = filters
        resp = self.client.request("POST", "/api/v1/mem0/graph/get_all", body)
        return list(resp.get("relations") or [])

    def delete_all(self, filters: Optional[Dict[str, Any]] = None) -> Dict[str, Any]:
        """Delete all graph relations matching filters."""
        body: Dict[str, Any] = {}
        if filters:
            body["filters"] = filters
        return self.client.request("POST", "/api/v1/mem0/graph/delete_all", body)
