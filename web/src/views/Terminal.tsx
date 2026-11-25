import { useEffect, useRef, useState } from "preact/hooks";
import { checkPin, type Device, repin } from "../crypto/device";
import { TermSession } from "../net/relay";
import type { Msg, Node } from "../proto/webproto";
import { navigate, onLinkClick } from "../router";
import { muxer, shellLabel } from "../shell";
import { createTerminal, type Terminal as Widget } from "../term/terminal";

type Status =
  | "starting" // widget loading
  | "waiting" // node offline: connects when it comes back
  | "connecting"
  | "open"
  | "reconnecting" // muxer node dropped: retrying with backoff
  | "dropped" // plain shell dropped: Enter starts a new one
  | "exited"
  | "failed"
  | "missing" // no such node in the room
  | "outdated" // node's tunn has no web terminals
  | "pin"; // host key changed: ask

const enc = new TextEncoder();
const dim = (s: string) => enc.encode(`\r\n\x1b[2m${s}\x1b[0m\r\n`);

/** One node, full screen: a single end-to-end terminal (PLAN-M4 §5–6). */
export function Terminal(p: { name: string; room: Msg; device: Device; relay: string; live: boolean }) {
  const el = useRef<HTMLDivElement>(null);
  const widget = useRef<Widget | null>(null);
  const sess = useRef<TermSession | null>(null);
  const timer = useRef<number | undefined>(undefined);
  const retry = useRef(0);
  const used = useRef(false); // a session ran in this widget before
  const disposed = useRef(false);
  const roomRef = useRef(p.room);
  roomRef.current = p.room;
  const [status, setStatus] = useState<Status>("starting");
  const [msg, setMsg] = useState("");
  const statusRef = useRef(status);
  statusRef.current = status;

  const node = (): Node | undefined => roomRef.current.nodes?.find((n) => n.name === p.name);
  const n = node();
  const mux = n ? muxer(n) : null;

  async function start(trustNewKey = false) {
    const t = widget.current;
    const cur = node();
    if (!t || disposed.current) return;
    window.clearTimeout(timer.current);
    sess.current?.close();
    setMsg("");
    if (!cur) return setStatus("missing");
    if (!cur.online || !cur.host_key) return setStatus("waiting");
    if (!cur.streams?.includes("web")) return setStatus("outdated");
    const room = roomRef.current.room ?? "";
    if (trustNewKey) await repin(room, cur.name, cur.host_key);
    else if ((await checkPin(room, cur.name, cur.host_key)) === "changed") return setStatus("pin");

    if (used.current) t.write(dim(muxer(cur) ? "[reattaching…]" : "[new session]"));
    used.current = true;
    setStatus(retry.current > 0 ? "reconnecting" : "connecting");
    let exited = false;
    let refused = false;
    const s = new TermSession(p.relay, p.device, cur.name, cur.host_key, t.size(), {
      onReady: () => {
        retry.current = 0;
        setStatus("open");
        t.focus();
      },
      onData: (b) => t.write(b),
      onExit: (code) => {
        exited = true;
        setMsg(`exit code ${code}`);
        t.write(dim(`[process exited with code ${code}]`));
      },
      onError: (e) => {
        refused = e.code !== undefined || !s.ready; // relay refusals and handshake failures don't retry
        setMsg(e.message);
      },
      onClose: () => {
        if (disposed.current || sess.current !== s) return;
        if (exited) return setStatus("exited");
        const now = node();
        if (now && !now.online) return setStatus("waiting");
        if (refused) return setStatus("failed");
        if (!muxer(now ?? cur)) {
          // A plain shell is gone for good: don't silently start a new one.
          t.write(dim("[connection lost]"));
          return setStatus("dropped");
        }
        // Muxer: reattach with backoff.
        setStatus("reconnecting");
        const wait = Math.min(1000 * 2 ** retry.current++, 30_000);
        timer.current = window.setTimeout(() => void start(), wait);
      },
    });
    sess.current = s;
  }

  // Widget lifetime = this page.
  useEffect(() => {
    let alive = true;
    void createTerminal(el.current!, {
      onData: (b) => {
        if (statusRef.current === "open") sess.current?.write(b);
      },
      onResize: (s) => {
        if (s.cols > 0 && s.rows > 0) sess.current?.resize(s);
      },
      onTitle: (title) => {
        document.title = title ? `${title} · ${p.name}` : p.name;
      },
    }).then((t) => {
      if (!alive) return t.dispose();
      widget.current = t;
      void start();
    });
    document.title = p.name;
    return () => {
      alive = false;
      disposed.current = true;
      window.clearTimeout(timer.current);
      sess.current?.close();
      widget.current?.dispose();
    };
  }, []);

  // An offline node connects as soon as it comes back.
  useEffect(() => {
    if (status === "waiting" && n?.online) {
      retry.current = 0;
      void start();
    }
  }, [status, n?.online]);

  // Overlay keys: Enter retries, Esc goes back. Captured before the terminal.
  const overlay = overlayFor(status, p.name, msg);
  useEffect(() => {
    if (!overlay) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") navigate("/");
      else if (e.key === "Enter" && overlay.retry) void start(status === "pin");
      else return;
      e.preventDefault();
      e.stopPropagation();
    };
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  }, [overlay?.title, overlay?.retry, status]);

  const badge =
    status === "open"
      ? { cls: "ok", text: "🔒 end-to-end" }
      : status === "connecting" || status === "starting"
        ? { cls: "muted", text: "connecting…" }
        : status === "reconnecting"
          ? { cls: "warn", text: "reattaching…" }
          : { cls: "bad", text: status };

  return (
    <div class="termpage">
      <header>
        <a href="/" class="back" onClick={(e) => onLinkClick(e, "/")} title="all nodes (esc when disconnected)">
          ←
        </a>
        <span class="name">{p.name}</span>
        <span class={mux ? "shell mux" : "shell"}>{n ? shellLabel(n) : ""}</span>
        <span class="spacer" />
        {n && !mux && n.online && (
          <span class="muted small hint" title="tunn.sh keeps no terminal state; a session manager does">
            the session ends when this page closes · <code>connect --shell tmux</code> (or herdr) keeps it
          </span>
        )}
        {!p.live && <span class="warn small">relay reconnecting…</span>}
        <span class={"badge " + badge.cls}>{badge.text}</span>
      </header>
      <div class="termbox">
        <div class="term" ref={el} />
        {overlay && (
          <div class="overlay">
            <div class="box">
              <h2>{overlay.title}</h2>
              {overlay.body && <p>{overlay.body}</p>}
              <p class="keys">
                {overlay.retry && (
                  <button type="button" class="primary" onClick={() => void start(status === "pin")}>
                    {overlay.retry} <kbd>enter</kbd>
                  </button>
                )}{" "}
                <button type="button" onClick={() => navigate("/")}>
                  All nodes <kbd>esc</kbd>
                </button>
              </p>
            </div>
          </div>
        )}
      </div>
    </div>
  );
}

function overlayFor(s: Status, name: string, msg: string): { title: string; body?: string; retry?: string } | null {
  switch (s) {
    case "waiting":
      return { title: `${name} is offline`, body: "This page connects as soon as it comes back." };
    case "dropped":
      return { title: "Connection lost", body: "The shell ended with the connection.", retry: "New session" };
    case "exited":
      return { title: "Session ended", body: msg || undefined, retry: "New session" };
    case "failed":
      return { title: "Couldn't connect", body: msg || undefined, retry: "Retry" };
    case "missing":
      return { title: `No node named ${name}`, body: "It isn't in this room (anymore)." };
    case "outdated":
      return {
        title: `${name} runs an older tunn`,
        body: "Restart it with the current client (ssh tunn.sh connect | sh) to use web terminals.",
        retry: "Retry",
      };
    case "pin":
      return {
        title: `The host key of ${name} changed`,
        body:
          "Expected only if tunn was reinstalled on it (its cache was wiped). Otherwise someone may be " +
          "impersonating it. Trust the new key?",
        retry: "Trust and connect",
      };
    default:
      return null;
  }
}
