"""Serial, bounded GitHub Release asset transfers."""

from email.utils import parsedate_to_datetime
import hashlib
import json
import os
import subprocess
import time
from urllib.error import HTTPError, URLError
from urllib.parse import quote, urlencode, urlsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener


class RequestError(RuntimeError):
    def __init__(self, operation, status=None, delay=None):
        super().__init__(f"{operation}: " + (f"GitHub HTTP {status}" if status else "GitHub connection failed"))
        self.status = status
        self.delay = delay


class SafeRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        target = urlsplit(newurl)
        if target.scheme != "https" or target.username is not None or req.get_method() != "GET":
            raise RequestError("unsafe GitHub asset redirect", code)
        # Authorization uses add_unredirected_header. Asset CDN redirects must
        # keep Range/Accept but must not forward GitHub credentials.
        return super().redirect_request(req, fp, code, msg, headers, newurl)


class GitHubTransport:
    def __init__(self, repo, tag):
        self.repo = repo
        self.tag = tag
        self.path = f"/repos/{repo}/releases"
        self.base = os.environ.get("GITHUB_API_URL", "https://api.github.com").rstrip("/")
        parsed = urlsplit(self.base)
        loopback = parsed.scheme == "http" and parsed.hostname in {"127.0.0.1", "::1", "localhost"}
        if (parsed.scheme != "https" and not loopback) or not parsed.netloc or parsed.username is not None:
            raise ValueError("GitHub API origin must be HTTPS")
        self.host = parsed.netloc
        self.token = os.environ.get("GH_TOKEN") or os.environ.get("GITHUB_TOKEN")
        if loopback:
            self.token = ""
        elif not self.token:
            token = subprocess.run(["gh", "auth", "token"], capture_output=True, text=True, timeout=10)
            self.token = token.stdout.strip() if token.returncode == 0 else ""
        self.opener = build_opener(SafeRedirect())
        self.not_before = 0
        self.next_write = 0

    @staticmethod
    def retry_delay(status, headers):
        retry_after = headers.get("Retry-After")
        if retry_after:
            try:
                return max(0, int(retry_after))
            except ValueError:
                try:
                    return max(0, parsedate_to_datetime(retry_after).timestamp() - time.time())
                except (ValueError, TypeError, OverflowError):
                    pass
        if headers.get("X-RateLimit-Remaining") == "0":
            try:
                return max(0, int(headers["X-RateLimit-Reset"]) - time.time())
            except (KeyError, ValueError):
                return 60
        if status == 429 or (status == 403 and retry_after):
            return 60
        if status >= 500:
            return 1
        return None

    def request(self, url, operation, method="GET", headers=None, body=None):
        req = Request(url, data=body, method=method, headers={
            "Accept": "application/vnd.github+json",
            "X-GitHub-Api-Version": "2022-11-28",
            "User-Agent": "treedb-release-publisher",
            **(headers or {}),
        })
        if self.token:
            req.add_unredirected_header("Authorization", f"Bearer {self.token}")
        wait = self.not_before - time.monotonic()
        if wait > 120:
            raise RequestError("GitHub requested a delay beyond the 120 second retry budget", 429)
        if method != "GET":
            wait = max(wait, self.next_write - time.monotonic())
        if wait > 0:
            time.sleep(wait)
        if method != "GET":
            self.next_write = time.monotonic() + 1
        try:
            return self.opener.open(req, timeout=90)
        except HTTPError as err:
            delay = self.retry_delay(err.code, err.headers)
            # GitHub secondary limits can return a headerless 403. Only treat it
            # as throttling when GitHub explicitly identifies the rate limit.
            if err.code == 403 and delay is None and b"secondary rate limit" in err.read(4096).lower():
                delay = 60
            err.close()
            if delay is not None:
                self.not_before = time.monotonic() + delay
            raise RequestError(operation, err.code, delay) from None
        except (URLError, TimeoutError, ConnectionError):
            self.not_before = time.monotonic() + 1
            raise RequestError(operation, delay=1) from None

    def json_request(self, url, operation, method="GET", headers=None, body=None):
        # GET, fixed-ID DELETE and label PATCH are safe to retry. Uploads are
        # reconciled by name/bytes by the publisher before retrying POST.
        for attempt in range(3):
            try:
                with self.request(url, operation, method, headers, body) as response:
                    return json.load(response) if response.status != 204 else None
            except RequestError as err:
                if method == "DELETE" and err.status == 404:
                    return None
                if err.delay is None or err.delay > 120 or attempt == 2:
                    raise
                self.not_before = max(self.not_before, time.monotonic() + 2 ** attempt)

    def release(self):
        return self.json_request(f"{self.base}{self.path}/tags/{quote(self.tag, safe='')}", "read release")

    def asset_page(self, release_id, page):
        return self.json_request(f"{self.base}{self.path}/{release_id}/assets?per_page=100&page={page}", "list release assets")

    def asset_url(self, asset):
        return f"{self.base}{self.path}/assets/{asset.id}"

    def read_asset(self, asset, max_bytes):
        if asset.state != "uploaded" or not 0 < asset.size <= max_bytes:
            raise ValueError(f"invalid metadata asset: {asset.name}")
        with self.request(self.asset_url(asset), f"read {asset.name}",
                          headers={"Accept": "application/octet-stream"}) as response:
            raw = response.read(max_bytes + 1)
        if len(raw) != asset.size or (asset.digest and asset.digest != f"sha256:{hashlib.sha256(raw).hexdigest()}"):
            raise ValueError(f"bytes changed while reading {asset.name}")
        return raw

    def asset_digest(self, asset):
        if asset.digest:
            return asset.digest
        checksum = hashlib.sha256()
        size = 0
        with self.request(self.asset_url(asset), f"verify {asset.name}",
                          headers={"Accept": "application/octet-stream"}) as response:
            while chunk := response.read(1 << 20):
                size += len(chunk)
                if size > asset.size:
                    raise ValueError(f"asset length changed: {asset.name}")
                checksum.update(chunk)
        if size != asset.size:
            raise ValueError(f"asset length changed: {asset.name}")
        return f"sha256:{checksum.hexdigest()}"

    def verify_range(self, asset):
        with self.request(self.asset_url(asset), f"check byte range for {asset.name}",
                          headers={"Accept": "application/octet-stream", "Range": "bytes=0-0"}) as response:
            if response.status != 206 or response.headers.get("Content-Range") != f"bytes 0-0/{asset.size}":
                raise ValueError(f"invalid HTTP Range response for {asset.name}")
            if len(response.read(2)) != 1:
                raise ValueError(f"unexpected HTTP Range byte count for {asset.name}")

    def upload(self, upload_url, name, size, body, label=None):
        url = upload_url.removesuffix("{?name,label}")
        parsed = urlsplit(url)
        allowed = {self.host}
        if self.host == "api.github.com":
            allowed.add("uploads.github.com")
        if (parsed.scheme != urlsplit(self.base).scheme or parsed.netloc not in allowed or
                parsed.query or parsed.fragment):
            raise ValueError("untrusted GitHub release upload URL")
        query = {"name": name}
        if label:
            query["label"] = label
        with self.request(f"{url}?{urlencode(query)}", f"upload {name}", "POST",
                          {"Content-Type": "application/octet-stream", "Content-Length": str(size)},
                          body) as response:
            return json.load(response)

    def delete(self, asset):
        self.json_request(self.asset_url(asset), f"delete {asset.name}", "DELETE")

    def set_label(self, asset, label):
        return self.json_request(self.asset_url(asset), f"mark {asset.name} committed", "PATCH",
                                 {"Content-Type": "application/json"}, json.dumps({"label": label}).encode())
