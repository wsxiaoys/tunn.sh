#!/usr/bin/env python3
"""Counting stub dev server for the Android Dev Preview pool acceptance run.

It exists so that "the page was not reloaded" is a NUMBER and not a screenshot:
every document GET is appended to a log file with a sequence number, and
`/__stats` answers with the counts. `/favicon.ico` is logged separately and
never counted as a document.

    python3 -u scripts/pool-stub.py <port> <log-path>

Used by .github/workflows/android-pool.yml; the app under test reaches it as
`http://<node>.tunn:<port>` through the app's own SOCKS proxy, and the terminal
printed URL the app extracts is `http://localhost:<port>`.
"""

import http.server
import json
import sys
import threading
import time

PORT = int(sys.argv[1])
LOG = sys.argv[2]
LOCK = threading.Lock()
DOC_GETS: list[str] = []
OTHER_GETS: list[str] = []

PAGE = """<!doctype html><meta charset="utf-8"><title>tunn pool stub</title>
<style>body{font:16px sans-serif;background:#111;color:#eee;margin:24px}</style>
<body>
<h1 id="page">tunn dev-server stub</h1>
<p>served path: {path}</p>
<p id="token">{token}</p>
<script>window.__POOL_TOKEN__ = "{token}";</script>
</body>"""


def record(kind: str, path: str) -> int:
    with LOCK:
        seq = len(DOC_GETS) + len(OTHER_GETS) + 1
        if kind == "DOC_GET":
            DOC_GETS.append(path)
        else:
            OTHER_GETS.append(path)
        with open(LOG, "a", encoding="utf-8") as fh:
            fh.write(
                "[%s] %s %s seq=%d\n"
                % (time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), kind, path, seq)
            )
    return seq


class Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, format, *args):  # the log file is the evidence, not stderr
        pass

    def send(self, code: int, body: bytes, ctype: str = "text/plain; charset=utf-8") -> None:
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Cache-Control", "no-store")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):  # noqa: N802 - BaseHTTPRequestHandler's spelling
        if self.path == "/__probe":
            return self.send(200, b"ok")
        if self.path == "/__stats":
            with LOCK:
                body = json.dumps(
                    {
                        "document_gets": len(DOC_GETS),
                        "paths": {p: DOC_GETS.count(p) for p in sorted(set(DOC_GETS))},
                        "other_gets": len(OTHER_GETS),
                    },
                    indent=2,
                ).encode()
            return self.send(200, body, "application/json")
        if self.path == "/favicon.ico":
            record("ICON_GET", self.path)
            return self.send(404, b"")
        seq = record("DOC_GET", self.path)
        name = self.path.strip("/").replace("/", "_") or "root"
        body = PAGE.format(path=self.path, token="tok-%s-%d" % (name, seq)).encode()
        self.send(200, body, "text/html; charset=utf-8")


if __name__ == "__main__":
    http.server.ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
