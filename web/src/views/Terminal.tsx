import { useEffect, useRef, useState } from "preact/hooks";
import { checkPin, type Device, repin } from "../crypto/device";
import { TOUCH, useMedia, useVisualViewport } from "../media";
import { TermSession } from "../net/relay";
import type { Msg, Node } from "../proto/webproto";
import { navigate, onLinkClick } from "../router";
import { muxer } from "../shell";
import { type Key, type Latches, latchedMods, NO_LATCHES, nextLatch, releaseOnce } from "../term/keys";
import { clampFont, createTerminal, type Terminal as Widget } from "../term/terminal";
import { Icon } from "./icons";
import { KeyBar } from "./KeyBar";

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
const FONT_KEY = "tunn.font";
const LINE_KEY = "tunn.line";
const storedFont = () => Number(localStorage.getItem(FONT_KEY)) || 0;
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

  // Touch screens: a header, on-screen keys, an optional input line.
  const touch = useMedia(TOUCH);
  const touchRef = useRef(touch);
  touchRef.current = touch;
  const page = useRef<HTMLDivElement>(null);
  useVisualViewport(page, touch);
  const [latches, setLatches] = useState<Latches>(NO_LATCHES);
  const latchRef = useRef(latches);
  latchRef.current = latches;
  const [more, setMore] = useState(false);
  const [line, setLine] = useState(() => localStorage.getItem(LINE_KEY) === "1");
  const [draft, setDraft] = useState("");
  const lineEl = useRef<HTMLTextAreaElement>(null);
  const [keyboard, setKeyboard] = useState(false); // a text field on this page has the focus
  const [note, setNote] = useState("");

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
        // On a phone, focusing would throw the keyboard over the screen unasked.
        if (!touchRef.current) t.focus();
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
      mods: () => latchedMods(latchRef.current),
      onModsUsed: () => setLatches(releaseOnce),
      onPinch: (px) => localStorage.setItem(FONT_KEY, String(px)),
      fontSize: storedFont() || (touchRef.current ? 13 : 0),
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

  // Which field holds the focus decides whether the soft keyboard is up.
  useEffect(() => {
    const check = () =>
      window.setTimeout(() => {
        const a = document.activeElement;
        setKeyboard(!!a && !!page.current?.contains(a) && (a.tagName === "TEXTAREA" || a.tagName === "INPUT"));
      });
    document.addEventListener("focusin", check);
    document.addEventListener("focusout", check);
    return () => {
      document.removeEventListener("focusin", check);
      document.removeEventListener("focusout", check);
    };
  }, []);

  useEffect(() => {
    if (!note) return;
    const id = window.setTimeout(() => setNote(""), 2500);
    return () => window.clearTimeout(id);
  }, [note]);

  const live = (): Widget | null => (statusRef.current === "open" ? widget.current : null);

  function sendKey(k: Key) {
    const t = live();
    if (!t) return;
    const held = latchedMods(latchRef.current);
    const m = k.mods ?? {};
    t.key(k.key, { ctrl: held.ctrl || !!m.ctrl, alt: held.alt || !!m.alt, shift: held.shift || !!m.shift });
    setLatches(releaseOnce);
  }

  function toggleKeyboard() {
    if (keyboard) (document.activeElement as HTMLElement | null)?.blur();
    else if (line) lineEl.current?.focus();
    else widget.current?.focus();
  }

  function toggleLine() {
    const on = !line;
    setLine(on);
    localStorage.setItem(LINE_KEY, on ? "1" : "0");
    // Hand the keyboard over to whichever field now takes the typing.
    if (keyboard) {
      if (on) requestAnimationFrame(() => lineEl.current?.focus());
      else widget.current?.focus();
    }
  }

  /** Sends the input line: its text, then Enter unless only inserting. */
  function submit(enter: boolean) {
    const t = live();
    if (!t) return setNote("Not connected");
    if (draft) t.type(draft);
    if (enter) t.key("Enter", { ctrl: false, alt: false, shift: false });
    setDraft("");
  }

  // Paste lands in the input line first: a multi-line clipboard sent straight
  // to a shell would run every line. One more tap sends it.
  async function paste() {
    let text = "";
    try {
      text = (await navigator.clipboard?.readText()) ?? "";
    } catch {
      return setNote("Clipboard not readable here: long-press the input line to paste");
    }
    if (!text) return setNote("Clipboard is empty");
    if (!line) {
      setLine(true);
      localStorage.setItem(LINE_KEY, "1");
    }
    setDraft((d) => d + text);
    requestAnimationFrame(() => {
      const f = lineEl.current;
      if (!f) return;
      f.focus();
      f.setSelectionRange(f.value.length, f.value.length);
    });
  }

  function zoom(step: number) {
    const cur = Number(getComputedStyle(el.current!).getPropertyValue("--term-font-size").replace("px", "")) || 14;
    const px = clampFont(cur + step);
    widget.current?.setFontSize(px);
    localStorage.setItem(FONT_KEY, String(px));
    setNote(`Font ${px}px`);
  }

  // The input line grows with its text, up to a few lines.
  useEffect(() => {
    const f = lineEl.current;
    if (!f) return;
    f.style.height = "auto";
    f.style.height = `${Math.min(f.scrollHeight, 120)}px`;
  }, [draft, line]);

  // Shown in the disconnect/exit overlay: tunn.sh keeps no terminal state.
  const hint =
    n && !mux && n.online
      ? "tunn.sh keeps no terminal state; the session ends when this page closes · connect --shell tmux (or herdr) keeps it"
      : "";
  // Overlay keys: Enter retries, Esc goes back. Captured before the terminal.
  const overlay = overlayFor(status, p.name, msg, hint);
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
  // A clean full screen when everything is fine: the badge fades out.
  const idle = status === "open" && p.live;

  return (
    <div class={"termpage" + (touch ? " touch" : "") + (keyboard ? " kb" : "")} ref={page}>
      {touch && (
        <header class="termbar">
          <a href="/" class="back" aria-label="All nodes" onClick={(e) => onLinkClick(e, "/")}>
            <Icon name="chevron-left" />
          </a>
          <span class={"dot " + badge.cls} aria-hidden="true" />
          <span class="title">
            <span class="name">{p.name}</span>
            <span class={"sub " + badge.cls}>{status === "open" ? (mux ?? "end-to-end") : badge.text}</span>
          </span>
          <span class="spacer" />
          <button type="button" class="tb" aria-label="Smaller text" onClick={() => zoom(-1)}>
            <span class="aa small">A</span>
          </button>
          <button type="button" class="tb" aria-label="Larger text" onClick={() => zoom(1)}>
            <span class="aa">A</span>
          </button>
          <button type="button" class="tb" aria-label="Paste" onPointerDown={(e) => e.preventDefault()} onClick={() => void paste()}>
            <Icon name="paste" />
          </button>
          <button
            type="button"
            class="tb"
            aria-label="Input line"
            aria-pressed={line}
            onPointerDown={(e) => e.preventDefault()}
            onClick={toggleLine}
          >
            <Icon name="line" />
          </button>
        </header>
      )}
      <div class="termbox">
        <div class="term" ref={el} />
        {!touch && <span class={"termstatus badge " + badge.cls + (idle ? " idle" : "")}>{badge.text}</span>}
        {note && <div class="toast" role="status">{note}</div>}
        {overlay && (
          <div class="overlay">
            <div class="box">
              <h2>{overlay.title}</h2>
              {overlay.body && <p>{overlay.body}</p>}
              {overlay.hint && <p class="muted small">{overlay.hint}</p>}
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
      {touch && line && (
        <form
          class="lineinput"
          onSubmit={(e) => {
            e.preventDefault();
            submit(true);
          }}
        >
          <textarea
            ref={lineEl}
            rows={1}
            value={draft}
            placeholder={`Type for ${p.name}…`}
            enterkeyhint="send"
            autocomplete="off"
            autocapitalize="off"
            autocorrect="off"
            spellcheck={false}
            onInput={(e) => setDraft(e.currentTarget.value)}
            onBeforeInput={(e) => {
              // Armed modifiers make the next character a chord for the terminal, not text.
              const m = latchedMods(latchRef.current);
              const ev = e as InputEvent;
              if (!(m.ctrl || m.alt) || ev.inputType !== "insertText" || !ev.data || [...ev.data].length !== 1) return;
              e.preventDefault();
              live()?.key(ev.data, m);
              setLatches(releaseOnce);
            }}
            onKeyDown={(e) => {
              if (e.key === "Enter" && !e.shiftKey && !e.isComposing) {
                e.preventDefault();
                submit(true);
              }
            }}
          />
          <button
            type="button"
            class="lb"
            aria-label="Insert without Enter"
            title="Insert without Enter"
            disabled={!draft}
            onPointerDown={(e) => e.preventDefault()}
            onClick={() => submit(false)}
          >
            <Icon name="insert" />
          </button>
          <button
            type="submit"
            class="lb send"
            aria-label="Send"
            title="Send (Enter)"
            onPointerDown={(e) => e.preventDefault()}
          >
            <Icon name="send" />
          </button>
        </form>
      )}
      {touch && (
        <KeyBar
          onKey={sendKey}
          latches={latches}
          onLatch={(m) => setLatches((l) => ({ ...l, [m]: nextLatch(l[m]) }))}
          expanded={more}
          onExpand={() => setMore((x) => !x)}
          keyboard={keyboard}
          onKeyboard={toggleKeyboard}
        />
      )}
    </div>
  );
}

function overlayFor(
  s: Status,
  name: string,
  msg: string,
  hint = "",
): { title: string; body?: string; retry?: string; hint?: string } | null {
  switch (s) {
    case "waiting":
      return { title: `${name} is offline`, body: "This page connects as soon as it comes back." };
    case "dropped":
      return { title: "Connection lost", body: "The shell ended with the connection.", retry: "New session", hint };
    case "exited":
      return { title: "Session ended", body: msg || undefined, retry: "New session", hint };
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
