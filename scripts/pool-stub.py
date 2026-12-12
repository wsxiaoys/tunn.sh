#!/usr/bin/env python3
"""Counting stub dev server for the Android Dev Preview pool acceptance run.

It exists so that "the page was not reloaded" is a NUMBER and not a screenshot:

* every **document** GET is appended to the log with a sequence number, and
  `/__stats` answers with the counts;
* the served HTML carries a sub-resource (`/__beat`) that the browser fetches
  only when it actually *parses and renders* the returned HTML. That fetch is
  logged as a **render beat**: a document GET alone would also be produced by a
  preflight or by a load whose body is then discarded, so the beat is what
  separates "the page rendered" from "the request was seen";
* `/favicon.ico` and any other non-document request are logged separately and
  never counted as a document.

    python3 -u scripts/pool-stub.py <port> <log-path>

Used by .github/workflows/android-pool.yml; the app under test reaches it as
`http://<node>.tunn:<port>` through the app's own SOCKS proxy, and the terminal
printed URL the app extracts is `http://localhost:<port>`.

The server speaks HTTP/1.0 and closes after every response. That is deliberate:
the stub is reached through the node's port forwarding, and a keep-alive
response there was observed to reach the WebView as an *empty* response
(`net::ERR_EMPTY_RESPONSE` in run 49029321676's hold window) even though the
request had arrived — a response framed by EOF relays reliably.
"""

import http.server
import json
import sys
import threading
import time
import traceback

PORT = int(sys.argv[1])
LOG = sys.argv[2]
LOCK = threading.Lock()
DOC_GETS: list[str] = []
BEATS: list[str] = []
OTHER_GETS: list[str] = []

PAGE = """<!doctype html><meta charset="utf-8"><title>tunn pool stub</title>
<style>body{font:16px sans-serif;background:#111;color:#eee;margin:24px}</style>
<body>
<h1 id="page">tunn dev-server stub</h1>
<p>served path: __PATH__</p>
<p id="token">__TOKEN__</p>
<img src="/__beat?doc=__SEQ__" width="1" height="1" alt="">
<script>window.__POOL_TOKEN__ = "__TOKEN__";</script>
</body>"""


def render_page(path: str, token: str, seq: int) -> bytes:
    # Substituted with str.replace, NOT str.format: the page carries CSS braces
    # (`body{font:…}`), and `.format()` reads those as replacement fields — which
    # raised `KeyError: 'font'` inside the handler, so every document GET closed
    # the connection with no response and the WebView reported the page as
    # `net::ERR_EMPTY_RESPONSE` (runs 49029321676 and 49034195417).
    return (
        PAGE.replace("__PATH__", path)
        .replace("__TOKEN__", token)
        .replace("__SEQ__", str(seq))
        .encode()
    )


def record(kind: str, path: str) -> int:
    with LOCK:
        seq = len(DOC_GETS) + len(BEATS) + len(OTHER_GETS) + 1
        if kind == "DOC_GET":
            DOC_GETS.append(path)
        elif kind == "BEAT":
            BEATS.append(path)
        else:
            OTHER_GETS.append(path)
        with open(LOG, "a", encoding="utf-8") as fh:
            fh.write(
                "[%s] %s %s seq=%d\n"
                % (time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), kind, path, seq)
            )
    return seq


class Handler(http.server.BaseHTTPRequestHandler):
    # HTTP/1.0 → one request per connection, answered and closed.
    protocol_version = "HTTP/1.0"

    def log_message(self, format, *args):  # the log file is the evidence, not stderr
        pass

    def send(self, code: int, body: bytes, ctype: str = "text/plain; charset=utf-8") -> None:
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Cache-Control", "no-store")
        self.send_header("Connection", "close")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):  # noqa: N802 - BaseHTTPRequestHandler's spelling
        # Any exception inside a handler makes BaseHTTPRequestHandler close the
        # connection with NO response, which the WebView reports as
        # `net::ERR_EMPTY_RESPONSE` — a silent, misleading failure. A bug of
        # exactly that shape (a missing format argument in the document branch)
        # cost a whole CI acceptance run, so this fails loudly instead: a 500
        # carrying the traceback, plus the traceback in a sidecar log.
        try:
            self._handle_get()
        except Exception:  # noqa: BLE001 - the point is to catch everything
            tb = traceback.format_exc()
            with open(LOG + ".errors", "a", encoding="utf-8") as fh:
                fh.write("[%s] %s\n%s\n"
                         % (time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), self.path, tb))
            try:
                self.send(500, tb.encode(), "text/plain; charset=utf-8")
            except Exception:  # noqa: BLE001 - headers may already be on the wire
                pass

    def _handle_get(self):
        path = self.path
        if path == "/__probe":
            return self.send(200, b"ok")
        if path == "/__selftest":
            # Served identically to `/`, but logged as a NON-document so the
            # host's own smoke check never pollutes the document count.
            seq = record("SELFTEST_GET", path)
            return self.send(200, render_page(path, "selftest", seq),
                             "text/html; charset=utf-8")
        if path == "/__stats":
            with LOCK:
                body = json.dumps(
                    {
                        "document_gets": len(DOC_GETS),
                        "render_beats": len(BEATS),
                        "paths": {p: DOC_GETS.count(p) for p in sorted(set(DOC_GETS))},
                        "other_gets": len(OTHER_GETS),
                    },
                    indent=2,
                ).encode()
            return self.send(200, body, "application/json")
        if path.startswith("/__beat"):
            record("BEAT", path)
            return self.send(200, b"\x89PNG\r\n\x1a\n", "image/png")
        if path == "/favicon.ico":
            record("ICON_GET", path)
            return self.send(404, b"")
        seq = record("DOC_GET", path)
        name = path.strip("/").replace("/", "_") or "root"
        body = render_page(path, "tok-%s-%d" % (name, seq), seq)
        self.send(200, body, "text/html; charset=utf-8")


if __name__ == "__main__":
    http.server.ThreadingHTTPServer(("127.0.0.1", PORT), Handler).serve_forever()
