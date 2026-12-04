import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "preact/hooks";
import { checkPin, type Device, repin } from "../crypto/device";
import { dbg } from "../debug";
import { type ConversationSource } from "../net/chat";
import { getMux, type Mux, releaseMux } from "../net/mux";
import { TermSession, type SysStats } from "../net/relay";
import { Sftp } from "../net/sftp";
import { runExec, type ExecResult } from "../net/exec";
import { saveUpload, sweepUploads, uploadsRoot } from "../net/uploads";
import type { Msg, Node } from "../proto/webproto";
import { navigate, onLinkClick } from "../router";
import { muxer } from "../shell";
import { createTerminal, type Terminal as Widget } from "../term/terminal";
import { toggleTheme, useTheme } from "../theme";
import { Files, debugCaches, lastCwd, prefetchRepo } from "./Files";
import { gitCmd } from "./changes";
import { ChatView } from "./chat";
import { Icon } from "./icons";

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
/** A path as one shell word: as is when safe, else single-quoted. */
const shellWord = (p: string) => (/^[\w@%+=:,./-]+$/.test(p) ? p : `'${p.replace(/'/g, `'\\''`)}'`);
const dim = (s: string) => enc.encode(`\r\n\x1b[2m${s}\x1b[0m\r\n`);

/** One node, full screen: a single end-to-end terminal. */
export function Terminal(p: { name: string; room: Msg; device: Device; relay: string; live: boolean }) {
  const el = useRef<HTMLDivElement>(null);
  const widget = useRef<Widget | null>(null);
  const sess = useRef<TermSession | null>(null);
  const muxRef = useRef<Mux | null>(null);
  const timer = useRef<number | undefined>(undefined);
  const retry = useRef(0);
  const used = useRef(false); // a session ran in this widget before
  const liveCwd = useRef(""); // the shell's own report (OSC 7), when it sends one
  const disposed = useRef(false);
  const roomRef = useRef(p.room);
  roomRef.current = p.room;
  const [status, setStatus] = useState<Status>("starting");
  const [msg, setMsg] = useState("");
  // Whether the resume transport is currently up (a subtle hint, never a teardown).
  const [linked, setLinked] = useState(true);
  const statusRef = useRef(status);
  statusRef.current = status;

  const page = useRef<HTMLDivElement>(null);
  const [note, setNote] = useState("");
  const [uploading, setUploading] = useState(false);
  const [dropping, setDropping] = useState(false);
  const [browsing, setBrowsing] = useState(false);
  const [startCwd, setStartCwd] = useState("");
  const [dir, setDir] = useState(""); // the shell's folder, for the status bar
  const [branch, setBranch] = useState(""); // git branch under it
  const [stats, setStats] = useState<SysStats | null>(null); // cpu/mem/disk sample
  const [chat, setChat] = useState(false);
  const [chatAvailable, setChatAvailable] = useState(false);
  const { theme } = useTheme();
  const branchCache = useRef(new Map<string, string>());

  // A stable adapter for ChatView: it dereferences sess.current lazily, so a
  // reconnect is picked up rather than pinned to the session at mount.
  const chatSource = useMemo<ConversationSource>(
    () => ({
      fetchConversation: (o) => sess.current?.fetchConversation(o) ?? Promise.resolve(null),
      sendPrompt: (t, o) => sess.current?.sendPrompt(t, o) ?? Promise.resolve(null),
    }),
    [],
  );

  // A theme flip repaints the terminal and tells the program (light/dark report).
  const firstTheme = useRef(true);
  useEffect(() => {
    if (firstTheme.current) return void (firstTheme.current = false);
    widget.current?.themeChanged();
  }, [theme]);

  // One file session per page, opened on first use (attach, the files panel).
  const files = useRef<Promise<Sftp> | null>(null);
  function sftp(): Promise<Sftp> {
    const cur = node();
    if (!cur?.host_key || statusRef.current !== "open") return Promise.reject(new Error("not connected"));
    if (!files.current) {
      const f = Sftp.connect(p.relay, p.device, cur.name, cur.host_key);
      const forget = () => {
        if (files.current === f) files.current = null;
      };
      files.current = f;
      f.then((s) => (s.onClose = forget), forget);
    }
    return files.current;
  }

  // One command per stream, what `ssh <node> <command>` runs. Stable: the
  // files panel reads it in an effect.
  const execCmd = useCallback(
    (command: string): Promise<ExecResult> => {
      const cur = node();
      if (!cur?.host_key || statusRef.current !== "open") {
        dbg("exec", "refused", `node=${!!cur} key=${!!cur?.host_key} status=${statusRef.current}`);
        return Promise.reject(new Error("not connected"));
      }
      return runExec(p.relay, p.device, cur.name, cur.host_key, command);
    },
    [p.relay, p.device, p.name],
  );

  // Warm the files panel's answers when the shell's folder moves, so opening
  // the panel later shows a result instead of a wait.
  const warm = useRef<number | undefined>(undefined);
  const scheduleWarm = useCallback(
    (path: string) => {
      dbg("warm", "schedule", path);
      window.clearTimeout(warm.current);
      warm.current = window.setTimeout(() => {
        if (statusRef.current !== "open") return;
        dbg("warm", "fire", path);
        void prefetchRepo(execCmd, sftp, path).catch(() => {});
      }, 1200);
    },
    [execCmd],
  );

  // Update the status bar's folder and look up its git branch, once per folder.
  const setWhere = useCallback(
    (path: string) => {
      liveCwd.current = path;
      setDir(path);
      if (!path) return setBranch("");
      const cached = branchCache.current.get(path);
      if (cached !== undefined) return setBranch(cached);
      void execCmd(gitCmd(path, "rev-parse --abbrev-ref HEAD")).then(
        (r) => {
          const b = r.code === 0 ? (r.out.trim().split("\n")[0] ?? "") : "";
          branchCache.current.set(path, b);
          if (liveCwd.current === path) setBranch(b);
        },
        () => {},
      );
    },
    [execCmd],
  );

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
    muxRef.current = getMux(p.relay, p.device, cur.name, cur.host_key);
    // While the resume client reattaches underneath, keep the terminal up and
    // show a subtle hint instead of tearing the session down.
    setLinked(true);
    muxRef.current.onLinkState = (up) => {
      if (!disposed.current) setLinked(up);
    };
    const s = new TermSession(muxRef.current, t.size(), {
      onReady: () => {
        retry.current = 0;
        setStatus("open");
        t.focus();
        dbg("ready", `node=${!!node()?.host_key}`, `live=${liveCwd.current}`);
        // A shell that doesn't report OSC 7 still has a folder to warm.
        const at = liveCwd.current;
        if (at) scheduleWarm(at);
        else void sess.current?.cwd().then(
          (c) => {
            dbg("cwd", "state", c);
            if (c) {
              setWhere(c);
              scheduleWarm(c);
            }
          },
          () => {},
        );
      },
      onData: (b) => t.write(b),
      onExit: (code) => {
        exited = true;
        setMsg(code ? `exited with code ${code}` : "");
        t.write(dim(`[process exited${code ? ` with code ${code}` : ""}]`));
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
      onCwd: (path) => {
        dbg("cwd", "osc7", path);
        setWhere(path);
        scheduleWarm(path);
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
      window.clearTimeout(warm.current);
      sess.current?.close();
      void files.current?.then((s) => s.close(), () => {});
      if (muxRef.current) releaseMux(muxRef.current);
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

  // A shell that never reports OSC 7 still moves: ask now and then, and warm
  // the files panel for wherever it went.
  useEffect(() => {
    if (status !== "open") return;
    const id = window.setInterval(() => {
      if (document.visibilityState !== "visible") return;
      void sess.current?.cwd().then((c) => {
        dbg("cwd", "poll", c);
        if (c && c !== liveCwd.current) {
          setWhere(c);
          scheduleWarm(c);
        }
      }, () => {});
    }, 20000);
    return () => window.clearInterval(id);
  }, [status, scheduleWarm, setWhere]);

  // The status bar's CPU/memory/disk sample and the conversation availability,
  // while a session is live.
  useEffect(() => {
    if (status !== "open") {
      setStats(null);
      setChatAvailable(false);
      setChat(false);
      return;
    }
    let alive = true;
    const tick = () => {
      if (document.visibilityState !== "visible") return;
      void sess.current?.stats().then((s) => {
        if (alive && s) setStats(s);
      }, () => {});
      // The node answers whether the active tab binds an agent transcript; only
      // then is there a Chat view to offer.
      void sess.current?.fetchConversation({ tabId: "" }).then((reply) => {
        if (!alive) return;
        const available =
          reply !== null &&
          typeof reply === "object" &&
          (reply as { available?: unknown }).available === true;
        setChatAvailable(available);
        if (!available) setChat(false);
      }, () => {});
    };
    tick();
    const id = window.setInterval(tick, 5000);
    return () => {
      alive = false;
      window.clearInterval(id);
    };
  }, [status]);

  // A console handle to check the prefetch: `await __tunn.cwd()`, then
  // `await __tunn.prefetch()`, then `__tunn.caches()`.
  useEffect(() => {
    const g = window as unknown as { __tunn?: unknown };
    g.__tunn = {
      live: () => liveCwd.current,
      cwd: () => sess.current?.cwd() ?? Promise.resolve(""),
      prefetch: (path?: string) => prefetchRepo(execCmd, sftp, path || liveCwd.current),
      caches: debugCaches,
      debug: (on = true) => localStorage.setItem("tunn.debug", on ? "1" : "0"),
      killMux: () => muxRef.current?.kill(), // e2e: force a session drop
    };
    return () => {
      delete g.__tunn;
    };
  }, [execCmd]);

  useEffect(() => {
    if (!note || uploading) return;
    const id = window.setTimeout(() => setNote(""), 2500);
    return () => window.clearTimeout(id);
  }, [note, uploading]);

  /** A path (shell-quoted) pasted into the terminal. */
  function insertPath(path: string) {
    widget.current?.paste(shellWord(path) + " ");
  }

  async function copyPath(path: string) {
    try {
      await navigator.clipboard.writeText(path);
      setNote("Path copied");
    } catch {
      setNote("Couldn't copy the path");
    }
  }

  function openFiles() {
    if (statusRef.current !== "open") return setNote("Not connected");
    (document.activeElement as HTMLElement | null)?.blur(); // keys go to the panel, not the shell
    // Show a folder at once: the shell's, else where the panel was last time.
    setStartCwd(liveCwd.current || lastCwd(p.name));
    setBrowsing(true);
  }

  function closeFiles() {
    setBrowsing(false);
    widget.current?.focus();
  }

  async function attach(list: File[]) {
    if (!list.length) return;
    if (statusRef.current !== "open") return setNote("Not connected");
    setUploading(true);
    try {
      const s = await sftp();
      // The node resolves its own uploads dir (honouring XDG) and advertises it;
      // fall back to the XDG data default for a node that reported none.
      const root = uploadsRoot(node()?.uploads);
      for (const f of list) {
        const name = f.name || "pasted.png";
        setNote(`Sending ${name}…`);
        const path = await saveUpload(s, root, f, (sent) => setNote(`Sending ${name}… ${Math.round((100 * sent) / (f.size || 1))}%`));
        insertPath(path);
        setNote(`Attached ${name}`);
      }
      void sweepUploads(s, root);
    } catch (e) {
      setNote(`Couldn't send: ${(e as Error).message}`);
    } finally {
      setUploading(false);
    }
  }

  // Desktop: paste an image, or drop files, onto the terminal.
  useEffect(() => {
    const box = page.current;
    if (!box) return;
    const filesOf = (dt: DataTransfer | null) => Array.from(dt?.files ?? []);
    const onPaste = (e: ClipboardEvent) => {
      const files = filesOf(e.clipboardData);
      // Text wins: a copied file in some apps carries its name as text too.
      if (!files.length || e.clipboardData?.getData("text/plain")) return;
      e.preventDefault();
      e.stopImmediatePropagation();
      void attach(files);
    };
    const hasFiles = (e: DragEvent) => !!e.dataTransfer?.types.includes("Files");
    const onDragOver = (e: DragEvent) => {
      if (!hasFiles(e)) return;
      e.preventDefault();
      setDropping(true);
    };
    const onDragLeave = (e: DragEvent) => {
      if (!box.contains(e.relatedTarget as globalThis.Node | null)) setDropping(false);
    };
    const onDrop = (e: DragEvent) => {
      setDropping(false);
      if (!hasFiles(e)) return;
      e.preventDefault();
      void attach(filesOf(e.dataTransfer));
    };
    box.addEventListener("paste", onPaste, true);
    box.addEventListener("dragover", onDragOver);
    box.addEventListener("dragleave", onDragLeave);
    box.addEventListener("drop", onDrop);
    return () => {
      box.removeEventListener("paste", onPaste, true);
      box.removeEventListener("dragover", onDragOver);
      box.removeEventListener("dragleave", onDragLeave);
      box.removeEventListener("drop", onDrop);
    };
  });

  // Shown in the disconnect/exit overlay: tunn.sh keeps no terminal state.
  const hint =
    n && !mux && n.online
      ? "tunn.sh keeps no terminal state; the session ends when this page closes · connect --shell tmux (or herdr) keeps it"
      : "";
  // Overlay keys: Enter retries, Esc goes back. Captured before the terminal.
  const overlay = overlayFor(status, p.name, msg, hint);
  // A layout effect: listening from the moment the overlay is painted (a
  // passive effect runs later, and a quick Esc would be lost).
  useLayoutEffect(() => {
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

  // The connection, as a dot by the name. Connected says nothing more: every
  // session is end-to-end, so that lives in the dot's tooltip, not on screen.
  const open = status === "open";
  const conn =
    open
      ? { cls: "ok", text: "" }
      : status === "connecting" || status === "starting"
        ? { cls: "muted", text: "connecting…" }
        : status === "reconnecting"
          ? { cls: "warn", text: "reattaching…" }
          : { cls: "bad", text: status };
  const connTitle = open
    ? `Connected · end-to-end encrypted${mux ? ` · ${mux}` : ""}`
    : conn.text;
  // Where the shell is (folder, branch) and what the machine is doing.
  const where = open && (dir || branch) && (
    <span class="where">
      {dir && (
        <button
          type="button"
          class="where-dir"
          title={`${dir} — click to copy`}
          onClick={() => void copyPath(dir)}
        >
          <Icon name="folder" />
          <span>{baseName(dir)}</span>
        </button>
      )}
      {branch && (
        <span class="where-branch" title={branch}>
          <Icon name="branch" />
          <span>{branch}</span>
        </span>
      )}
    </span>
  );
  const statsRow = open && (
    <span class="stats">
      <Stat label="cpu" value={stats?.cpu} />
      <Stat label="mem" value={stats?.mem} />
      <Stat label="disk" value={stats?.disk} />
    </span>
  );

  return (
    <div class="termpage" data-status={status} ref={page}>
      {open && !linked && (
        <div class="relink" role="status" aria-live="polite" title="Tunn.sh is reconnecting this session; the shell keeps running.">
          <span class="dot warn" aria-hidden="true" />
          <span>reconnecting…</span>
        </div>
      )}
      <header class="termhead">
        <a href="/" class="th-back" aria-label="All nodes" title="All nodes" onClick={(e) => onLinkClick(e, "/")}>
          <Icon name="chevron-left" />
        </a>
        <span class="th-id" title={connTitle}>
          <span class={"dot " + conn.cls} aria-hidden="true" />
          <span class="th-name">{p.name}</span>
        </span>
        {conn.text && <span class={"conn " + conn.cls}>{conn.text}</span>}
        {where}
        <span class="spacer" />
        {statsRow}
        <button
          type="button"
          class="th-theme"
          aria-label={theme === "dark" ? "Switch to light theme" : "Switch to dark theme"}
          title={theme === "dark" ? "Light theme" : "Dark theme"}
          onClick={() => toggleTheme()}
        >
          <Icon name={theme === "dark" ? "sun" : "moon"} />
        </button>
        {chatAvailable && (
          <button
            type="button"
            class="th-chat"
            aria-label={chat ? "Terminal" : "Chat"}
            aria-pressed={chat}
            title={chat ? "Terminal" : "Chat"}
            disabled={status !== "open"}
            onClick={() => {
              const next = !chat;
              setChat(next);
              if (!next) requestAnimationFrame(() => widget.current?.focus());
            }}
          >
            <Icon name="chat" />
          </button>
        )}
        <button
          type="button"
          class="th-files"
          aria-label="Files"
          title="Files"
          disabled={status !== "open"}
          onClick={openFiles}
        >
          <Icon name="folder" />
        </button>
      </header>
      <div class="termbox">
        <div class={"term" + (chat ? " hidden" : "")} ref={el} />
        {chat && (
          <ChatView
            source={chatSource}
            tabId=""
            onFallback={() => {
              setChat(false);
              requestAnimationFrame(() => widget.current?.focus());
            }}
          />
        )}
        {note && <div class="toast" role="status">{note}</div>}
        {dropping && (
          <div class="dropzone">
            <span>Drop to send to {p.name}</span>
          </div>
        )}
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
                  Back <kbd>esc</kbd>
                </button>
              </p>
            </div>
          </div>
        )}
      </div>
      {browsing && (
        <Files
          node={p.name}
          sftp={sftp}
          exec={execCmd}
          initialCwd={startCwd}
          terminalCwd={() => {
            const reported = liveCwd.current;
            return reported ? Promise.resolve(reported) : sess.current?.cwd() ?? Promise.resolve("");
          }}
          onClose={closeFiles}
          onInsert={(path) => {
            insertPath(path);
            setNote("Path inserted");
          }}
          onNote={setNote}
        />
      )}
    </div>
  );
}

/** The last path segment, for the status bar. */
function baseName(p: string): string {
  const parts = p.split("/").filter(Boolean);
  return parts[parts.length - 1] ?? "/";
}

/** A resource as a label and a number; colored only once it runs high. */
function level(v: number | undefined): "" | "warn" | "bad" {
  if (v === undefined || v < 0) return "";
  if (v >= 95) return "bad";
  if (v >= 90) return "warn";
  return "";
}

function Stat({ label, value }: { label: string; value: number | undefined }) {
  const known = value !== undefined && value >= 0;
  return (
    <span class={"stat " + level(value)} title={`${label} ${known ? `${value}%` : "unknown"}`}>
      <span class="stat-label">{label}</span>
      <span class="stat-val">{known ? `${value}%` : "—"}</span>
    </span>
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
      return { title: "Connection lost", body: "The shell ended with the connection.", retry: "Reconnect", hint };
    case "exited":
      return { title: "Session ended", body: msg || undefined, retry: "Reconnect", hint };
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
