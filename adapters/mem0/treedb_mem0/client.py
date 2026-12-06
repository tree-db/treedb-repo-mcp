"""Stdlib-only persistent HTTP keep-alive client for TreeDB's /api/v1/mem0/ gateway."""

from __future__ import annotations

import http.client
import json
import threading
import urllib.parse
from typing import Any, Dict, Optional


class TreeDBMem0Error(RuntimeError):
    """Raised when the TreeDB mem0 HTTP gateway returns an error response."""

    def __init__(self, status: int, message: str) -> None:
        super().__init__(f"TreeDB mem0 API error ({status}): {message}")
        self.status = status
        self.message = message


class TreeDBMem0Client:
    """Thread-safe persistent HTTP/1.1 keep-alive client for /api/v1/mem0/.

    Automatically reconnects and retries once on stale keep-alive socket errors
    (RemoteDisconnected, BrokenPipeError, ConnectionResetError, BadStatusLine).
    """

    def __init__(
        self,
        url: str = "http://127.0.0.1:7338",
        timeout: float = 30.0,
        headers: Optional[Dict[str, str]] = None,
    ) -> None:
        parsed = urllib.parse.urlparse(url.rstrip("/"))
        if parsed.scheme not in ("http", "https"):
            raise ValueError(f"Unsupported URL scheme: {url!r}")
        self.base_url = url.rstrip("/")
        self._scheme = parsed.scheme
        self._host = parsed.hostname or "127.0.0.1"
        self._port = parsed.port or (443 if self._scheme == "https" else 80)
        self._base_path = parsed.path.rstrip("/")
        self._timeout = float(timeout)
        self._extra_headers = dict(headers or {})
        self._local = threading.local()

    def _get_conn(self) -> http.client.HTTPConnection:
        conn: Optional[http.client.HTTPConnection] = getattr(self._local, "conn", None)
        if conn is None:
            if self._scheme == "https":
                conn = http.client.HTTPSConnection(
                    self._host, self._port, timeout=self._timeout
                )
            else:
                conn = http.client.HTTPConnection(
                    self._host, self._port, timeout=self._timeout
                )
            self._local.conn = conn
        return conn

    def _reset_conn(self) -> None:
        conn: Optional[http.client.HTTPConnection] = getattr(self._local, "conn", None)
        if conn is not None:
            try:
                conn.close()
            except Exception:
                pass
            self._local.conn = None

    def close(self) -> None:
        """Close the current thread's persistent HTTP connection."""
        self._reset_conn()

    def request(
        self,
        method: str,
        path: str,
        payload: Optional[Dict[str, Any]] = None,
    ) -> Dict[str, Any]:
        """Send a JSON HTTP request over the keep-alive connection."""
        full_path = f"{self._base_path}{path}"
        body: Optional[bytes] = None
        req_headers = {
            "Accept": "application/json",
            "Connection": "keep-alive",
        }
        req_headers.update(self._extra_headers)
        if payload is not None:
            body = json.dumps(payload, separators=(",", ":")).encode("utf-8")
            req_headers["Content-Type"] = "application/json"

        last_err: Optional[BaseException] = None
        for attempt in range(2):
            conn = self._get_conn()
            try:
                conn.request(method, full_path, body=body, headers=req_headers)
                resp = conn.getresponse()
                raw = resp.read()
                status = resp.status
            except (
                http.client.RemoteDisconnected,
                http.client.BadStatusLine,
                http.client.CannotSendRequest,
                http.client.ResponseNotReady,
                BrokenPipeError,
                ConnectionResetError,
                ConnectionAbortedError,
            ) as exc:
                last_err = exc
                self._reset_conn()
                if attempt == 0:
                    continue
                raise
            except Exception:
                self._reset_conn()
                raise

            data: Dict[str, Any] = {}
            if raw:
                try:
                    decoded = json.loads(raw.decode("utf-8"))
                    if isinstance(decoded, dict):
                        data = decoded
                except Exception:
                    data = {"error": raw.decode("utf-8", errors="replace")}

            if status >= 400:
                msg = str(data.get("error") or f"HTTP {status}")
                raise TreeDBMem0Error(status, msg)
            return data

        raise RuntimeError(f"TreeDB mem0 request failed: {last_err}")

    def health(self) -> Dict[str, Any]:
        """Query /health on the TreeDB memory-serve instance."""
        return self.request("GET", "/health")
