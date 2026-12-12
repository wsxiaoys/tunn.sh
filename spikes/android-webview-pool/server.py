#!/usr/bin/env python3
"""Minimal stdlib HTTP server for the Android WebView keep-alive pool spike.

Serves an HTML document at /page/<slot> carrying a unique per-response JS token
in `window.__PROBE_TOKEN__` and disables caching (`Cache-Control: no-store`) so
any reload is guaranteed to produce a fresh GET request in the server log.
"""

from __future__ import annotations

import argparse
import datetime
import json
import sys
import threading
import uuid
from collections import defaultdict
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import TextIO


class ProbeServerState:
    def __init__(self, log_file: TextIO | None) -> None:
        self._lock = threading.Lock()
        self._seq = 0
        self._path_counts: dict[str, int] = defaultdict(int)
        self._log_file = log_file

    def record_document_get(self, path: str) -> tuple[int, int, str]:
        with self._lock:
            self._seq += 1
            self._path_counts[path] += 1
            seq = self._seq
            count = self._path_counts[path]
            slot = path.rsplit("/", 1)[-1] or "root"
            token = f"tok-{slot}-{seq}-{uuid.uuid4().hex[:8]}"
            ts = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%fZ")
            line = f"[{ts}] GET {path} seq={seq} path_gets={count} token={token}"
            self._emit(line)
            return seq, count, token

    def record_other(self, method: str, path: str, status: int) -> None:
        with self._lock:
            ts = datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%S.%fZ")
            line = f"[{ts}] {method} {path} status={status}"
            self._emit(line)

    def stats(self) -> dict[str, object]:
        with self._lock:
            return {
                "total_document_gets": self._seq,
                "path_counts": dict(self._path_counts),
            }

    def _emit(self, line: str) -> None:
        print(line, flush=True)
        if self._log_file is not None:
            self._log_file.write(line + "\n")
            self._log_file.flush()


class ProbeRequestHandler(BaseHTTPRequestHandler):
    state: ProbeServerState  # set on subclass

    def log_message(self, format: str, *args: object) -> None:
        # Suppress default stderr format; we log structured lines in ProbeServerState.
        return

    def do_GET(self) -> None:
        path = self.path.split("?", 1)[0]
        if path == "/health":
            body = b"ok\n"
            self.send_response(200)
            self.send_header("Content-Type", "text/plain; charset=utf-8")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return

        if path == "/stats":
            body = (json.dumps(self.state.stats(), indent=2) + "\n").encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "application/json; charset=utf-8")
            self.send_header("Cache-Control", "no-store")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return

        if path.startswith("/page/"):
            seq, count, token = self.state.record_document_get(path)
            html = f"""<!doctype html>
<html>
<head>
  <meta charset="utf-8">
  <title>Probe {path}</title>
  <script>
    window.__PROBE_TOKEN__ = {json.dumps(token)};
    window.__PROBE_SEQ__ = {seq};
    window.__PROBE_PATH_GETS__ = {count};
    window.__PROBE_CREATED_AT__ = Date.now();
  </script>
</head>
<body>
  <h1 id="path">{path}</h1>
  <p id="token">{token}</p>
  <p id="meta">seq={seq} path_gets={count}</p>
</body>
</html>
"""
            body = html.encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "text/html; charset=utf-8")
            self.send_header("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
            self.send_header("Pragma", "no-cache")
            self.send_header("Expires", "0")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return

        self.state.record_other("GET", self.path, 404)
        body = b"not found\n"
        self.send_response(404)
        self.send_header("Content-Type", "text/plain; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


def main() -> int:
    parser = argparse.ArgumentParser(description="Android WebView pool spike HTTP server")
    parser.add_argument("--host", default="0.0.0.0", help="Bind host (default: 0.0.0.0)")
    parser.add_argument("--port", type=int, default=8765, help="Bind port (default: 8765)")
    parser.add_argument("--log", default="", help="Optional path to append request log lines")
    args = parser.parse_args()

    log_file: TextIO | None = open(args.log, "a", encoding="utf-8") if args.log else None
    state = ProbeServerState(log_file)

    class BoundHandler(ProbeRequestHandler):
        pass

    BoundHandler.state = state

    server = ThreadingHTTPServer((args.host, args.port), BoundHandler)
    print(f"probe_server listening on http://{args.host}:{args.port}", flush=True)
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()
        if log_file is not None:
            log_file.close()
    return 0


if __name__ == "__main__":
    sys.exit(main())
