import { useEffect, useRef, useState } from "preact/hooks";
import type { Device } from "../crypto/device";
import { TermSession } from "../net/relay";
import { createTerminal, type Terminal } from "../term/terminal";

type Status = "connecting" | "open" | "exited" | "dropped" | "failed";

/** One terminal tab: a wterm widget fed by a Noise session to the node. */
export function TerminalTab(p: {
  visible: boolean;
  relay: string;
  device: Device;
  node: string;
  hostKey: string;
  shell?: string;
  onClose: () => void;
}) {
  const el = useRef<HTMLDivElement>(null);
  const term = useRef<Terminal | null>(null);
  const sess = useRef<TermSession | null>(null);
  const [status, setStatus] = useState<Status>("connecting");
  const [msg, setMsg] = useState("");
  const retry = useRef(0);
  const timer = useRef<number | undefined>(undefined);
  const disposed = useRef(false);

  function connect() {
    const t = term.current;
    if (!t || disposed.current) return;
    setStatus("connecting");
    let exited = false;
    let failed = false;
    const s = new TermSession(p.relay, p.device, p.node, p.hostKey, t.size(), {
      onReady: () => {
        retry.current = 0;
        setStatus("open");
        t.focus();
      },
      onData: (b) => t.write(b),
      onExit: (code) => {
        exited = true;
        setStatus("exited");
        setMsg(`process exited (${code})`);
        t.write(new TextEncoder().encode(`\r\n\x1b[2m[process exited with code ${code}]\x1b[0m\r\n`));
      },
      onError: (e) => {
        failed = e.code !== undefined || !s.ready; // relay refusals and handshake failures don't retry
        setMsg(e.message);
      },
      onClose: () => {
        if (disposed.current || exited) return;
        if (failed) {
          setStatus("failed");
          return;
        }
        // Dropped mid-session: reconnect with backoff (a new shell unless
        // the node runs a session manager via --shell).
        setStatus("dropped");
        const wait = Math.min(1000 * 2 ** retry.current++, 30_000);
        timer.current = window.setTimeout(() => {
          t.write(new TextEncoder().encode("\r\n\x1b[2m[reconnecting…]\x1b[0m\r\n"));
          connect();
        }, wait);
      },
    });
    sess.current = s;
  }

  useEffect(() => {
    let alive = true;
    void createTerminal(el.current!, {
      onData: (b) => sess.current?.write(b),
      onResize: (s) => {
        if (s.cols > 0 && s.rows > 0) sess.current?.resize(s);
      },
    }).then((t) => {
      if (!alive) {
        t.dispose();
        return;
      }
      term.current = t;
      connect();
    });
    return () => {
      alive = false;
      disposed.current = true;
      window.clearTimeout(timer.current);
      sess.current?.close();
      term.current?.dispose();
    };
  }, []);

  useEffect(() => {
    if (p.visible) term.current?.focus();
  }, [p.visible]);

  return (
    <div class="termwrap" style={{ display: p.visible ? "flex" : "none" }}>
      <div class="termbar">
        <span>
          {p.node} <span class="muted">{p.shell ? `· ${p.shell}` : "· login shell"}</span>
        </span>
        <span class={"status " + status}>
          {status === "open" ? "🔒 end-to-end" : status}
          {msg && status !== "open" ? ` · ${msg}` : ""}
        </span>
        {(status === "exited" || status === "failed" || status === "dropped") && (
          <button
            type="button"
            onClick={() => {
              window.clearTimeout(timer.current);
              retry.current = 0;
              setMsg("");
              connect();
            }}
          >
            {status === "exited" ? "Restart" : "Reconnect"}
          </button>
        )}
        <button type="button" onClick={p.onClose}>
          Close
        </button>
      </div>
      <div class="term" ref={el} />
    </div>
  );
}
