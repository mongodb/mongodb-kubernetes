"""Recording HTTP forward proxy for the search metrics forwarder e2e tests.

The metrics forwarder collector reaches this server through its HTTP_PROXY environment variable, so its OTLP
exports to Ops Manager arrive as absolute-URI requests. Each one is relayed unchanged to Ops Manager, and the
request body and Ops Manager's answer are recorded. Path-only requests under /_tap/ are the API the tests read the
recordings from.

The file is shipped to a plain python image through a ConfigMap, so it must only use the standard library.

Environment:
  TAP_PORT                 listen port, 8080 by default
  TAP_ALLOWED_UPSTREAMS    comma-separated host:port list the proxy may forward to, "*" allows any upstream
  TAP_MAX_RECORDED_BYTES   cap on the retained export bodies, older exports are evicted first
"""

import base64
import binascii
import collections
import http.client
import http.server
import json
import os
import re
import sys
import threading
import time
import uuid
from urllib.parse import parse_qs, urlsplit

OTLP_METRICS_PATH = re.compile(r"^/agents/api/otlp/(?P<group_id>[^/]+)/v1/metrics$")

# RFC 9110 hop-by-hop headers plus the proxy-specific ones, never forwarded in either direction.
HOP_BY_HOP_HEADERS = frozenset(
    [
        "connection",
        "keep-alive",
        "proxy-authenticate",
        "proxy-authorization",
        "proxy-connection",
        "te",
        "trailer",
        "transfer-encoding",
        "upgrade",
        "expect",
    ]
)

UPSTREAM_TIMEOUT_SECONDS = 30
RESPONSE_SNIPPET_BYTES = 512
MAX_RECORDED_CALLS = 500


class Recorder:
    def __init__(self, max_recorded_bytes: int):
        self.instance = uuid.uuid4().hex
        self.max_recorded_bytes = max_recorded_bytes
        self._lock = threading.Lock()
        self._seq = 0
        self._exports = collections.deque()
        self._recorded_bytes = 0
        self._evicted = 0
        self._calls = collections.deque(maxlen=MAX_RECORDED_CALLS)

    def record_export(self, export: dict, body: bytes):
        with self._lock:
            self._seq += 1
            export["seq"] = self._seq
            export["body_b64"] = base64.b64encode(body).decode("ascii")
            self._exports.append(export)
            self._recorded_bytes += len(body)
            while self._recorded_bytes > self.max_recorded_bytes and len(self._exports) > 1:
                evicted = self._exports.popleft()
                self._recorded_bytes -= evicted["body_size"]
                self._evicted += 1

    def record_call(self, call: dict):
        with self._lock:
            self._calls.append(call)

    def exports_after(self, after: int, limit: int) -> dict:
        with self._lock:
            exports = [e for e in self._exports if e["seq"] > after][:limit]
            return {**self._summary(), "exports": exports}

    def calls(self) -> dict:
        with self._lock:
            return {**self._summary(), "calls": list(self._calls)}

    def summary(self) -> dict:
        with self._lock:
            return self._summary()

    def reset(self):
        with self._lock:
            self._exports.clear()
            self._calls.clear()
            self._recorded_bytes = 0
            self._evicted = 0

    def _summary(self) -> dict:
        return {
            "instance": self.instance,
            "last_seq": self._seq,
            "retained_exports": len(self._exports),
            "retained_bytes": self._recorded_bytes,
            "evicted_exports": self._evicted,
        }


def basic_auth_username(authorization: str | None) -> str | None:
    """Returns only the username of a Basic Authorization header; the password is never recorded."""
    if not authorization or not authorization.lower().startswith("basic "):
        return None
    try:
        decoded = base64.b64decode(authorization[6:].strip(), validate=True).decode("utf-8", "replace")
    except (binascii.Error, ValueError):
        return None
    return decoded.split(":", 1)[0]


def normalize_authority(authority: str) -> str:
    authority = authority.lower()
    if authority.startswith("["):
        return authority if "]:" in authority else f"{authority}:80"
    return authority if ":" in authority else f"{authority}:80"


class TapHandler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server_version = "metrics-forwarder-tap"

    recorder: Recorder
    allowed_upstreams: frozenset[str] | None

    def do_GET(self):
        self._dispatch()

    def do_POST(self):
        self._dispatch()

    def do_PUT(self):
        self._dispatch()

    def do_PATCH(self):
        self._dispatch()

    def do_DELETE(self):
        self._dispatch()

    def do_HEAD(self):
        self._dispatch()

    def do_CONNECT(self):
        # A CONNECT tunnel is opaque TLS, the tap could not see the exports through it.
        self.recorder.record_call(self._call_entry(self.path, 501, "CONNECT is not supported"))
        self._send_json(501, {"error": "CONNECT is not supported, the tap only intercepts plain HTTP"})

    def log_message(self, format, *args):
        sys.stderr.write("%s %s\n" % (self.log_date_time_string(), format % args))

    def _dispatch(self):
        if self.path.startswith("/"):
            self._handle_management()
        else:
            self._handle_proxy()

    def _handle_management(self):
        url = urlsplit(self.path)
        query = parse_qs(url.query)
        self._read_body()
        if self.command == "GET" and url.path == "/_tap/health":
            self._send_json(200, {"status": "ok", **self.recorder.summary()})
        elif self.command == "GET" and url.path == "/_tap/exports":
            after = int(query.get("after", ["0"])[0])
            limit = int(query.get("limit", ["100"])[0])
            self._send_json(200, self.recorder.exports_after(after, limit))
        elif self.command == "GET" and url.path == "/_tap/calls":
            self._send_json(200, self.recorder.calls())
        elif self.command == "POST" and url.path == "/_tap/reset":
            self.recorder.reset()
            self._send_json(200, self.recorder.summary())
        else:
            self._send_json(404, {"error": f"unknown tap endpoint {self.command} {url.path}"})

    def _handle_proxy(self):
        url = urlsplit(self.path)
        body = self._read_body()
        if url.scheme != "http" or not url.hostname:
            self._reject(400, f"unsupported proxy request target {self.path}")
            return
        authority = normalize_authority(url.netloc)
        if self.allowed_upstreams is not None and authority not in self.allowed_upstreams:
            self._reject(403, f"upstream {authority} is not in TAP_ALLOWED_UPSTREAMS")
            return

        path = url.path or "/"
        target = f"{path}?{url.query}" if url.query else path
        headers = self._forwarded_headers(self.headers, url.netloc)
        if body or self.command in ("POST", "PUT", "PATCH"):
            headers["Content-Length"] = str(len(body))

        started = time.time()
        error = None
        try:
            connection = http.client.HTTPConnection(url.hostname, url.port or 80, timeout=UPSTREAM_TIMEOUT_SECONDS)
            try:
                connection.request(self.command, target, body=body, headers=headers)
                upstream = connection.getresponse()
                status, reason = upstream.status, upstream.reason
                response_headers = upstream.getheaders()
                response_body = upstream.read()
            finally:
                connection.close()
        except (OSError, http.client.HTTPException) as e:
            error = f"{type(e).__name__}: {e}"
            status, reason = 502, "Bad Gateway"
            response_headers = [("Content-Type", "application/json")]
            response_body = json.dumps({"error": f"upstream {authority} failed: {error}"}).encode()
        elapsed_ms = int((time.time() - started) * 1000)

        match = OTLP_METRICS_PATH.match(path)
        if self.command == "POST" and match:
            self.recorder.record_export(
                {
                    "received_at": started,
                    "upstream": authority,
                    "path": path,
                    "group_id": match.group("group_id"),
                    "auth_username": basic_auth_username(self.headers.get("Authorization")),
                    "content_type": self.headers.get("Content-Type"),
                    "content_encoding": self.headers.get("Content-Encoding"),
                    "user_agent": self.headers.get("User-Agent"),
                    "body_size": len(body),
                    "upstream_status": status,
                    "upstream_error": error,
                    "upstream_elapsed_ms": elapsed_ms,
                    "upstream_response_snippet": response_body[:RESPONSE_SNIPPET_BYTES].decode("utf-8", "replace"),
                },
                body,
            )
        else:
            self.recorder.record_call(self._call_entry(self.path, status, error))

        self.send_response_only(status, reason)
        for name, value in response_headers:
            if name.lower() not in HOP_BY_HOP_HEADERS and name.lower() != "content-length":
                self.send_header(name, value)
        self.send_header("Content-Length", str(len(response_body)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(response_body)
        self.log_request(status, len(response_body))

    def _forwarded_headers(self, incoming, authority: str) -> dict[str, str]:
        connection_tokens = {t.strip().lower() for t in incoming.get("Connection", "").split(",") if t.strip()}
        headers = {}
        for name, value in incoming.items():
            lowered = name.lower()
            if lowered in HOP_BY_HOP_HEADERS or lowered in connection_tokens or lowered == "content-length":
                continue
            headers[name] = value
        headers["Host"] = authority
        return headers

    def _read_body(self) -> bytes:
        if "chunked" in self.headers.get("Transfer-Encoding", "").lower():
            return self._read_chunked_body()
        length = int(self.headers.get("Content-Length") or 0)
        return self.rfile.read(length) if length > 0 else b""

    def _read_chunked_body(self) -> bytes:
        chunks = []
        while True:
            size = int(self.rfile.readline().split(b";", 1)[0].strip(), 16)
            if size == 0:
                # Discard the trailer section up to the terminating empty line.
                while self.rfile.readline() not in (b"\r\n", b"\n", b""):
                    pass
                return b"".join(chunks)
            chunks.append(self.rfile.read(size))
            self.rfile.readline()

    def _reject(self, status: int, message: str):
        self.recorder.record_call(self._call_entry(self.path, status, message))
        self._send_json(status, {"error": message})

    def _call_entry(self, target: str, status: int, error: str | None) -> dict:
        return {
            "received_at": time.time(),
            "method": self.command,
            "target": target,
            "status": status,
            "error": error,
        }

    def _send_json(self, status: int, payload: dict):
        data = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(data)


def main():
    port = int(os.environ.get("TAP_PORT", "8080"))
    allowed = os.environ.get("TAP_ALLOWED_UPSTREAMS", "").strip()
    max_recorded_bytes = int(os.environ.get("TAP_MAX_RECORDED_BYTES", str(32 * 1024 * 1024)))

    TapHandler.recorder = Recorder(max_recorded_bytes)
    if allowed == "*":
        TapHandler.allowed_upstreams = None
    else:
        TapHandler.allowed_upstreams = frozenset(
            normalize_authority(a.strip()) for a in allowed.split(",") if a.strip()
        )

    server = http.server.ThreadingHTTPServer(("", port), TapHandler)
    server.daemon_threads = True
    print(
        f"metrics forwarder tap {TapHandler.recorder.instance} listening on :{port}, "
        f"allowed upstreams: {sorted(TapHandler.allowed_upstreams) if TapHandler.allowed_upstreams is not None else '*'}",
        flush=True,
    )
    server.serve_forever()


if __name__ == "__main__":
    main()
