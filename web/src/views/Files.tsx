import { useEffect, useLayoutEffect, useMemo, useRef, useState } from "preact/hooks";
import { basename, dirname, type Entry, join, NO_SUCH_FILE, type Sftp, SftpError } from "../net/sftp";
import type { ExecResult } from "../net/exec";
import { dbg } from "../debug";
import { type Branch, type Change, gitCmd, groupChanges, MARK_WORD, mark, parseBranch, parseChanges, parseStatus, shellWord, statusCmd } from "./changes";
import { ago, kindOf, size, tilde } from "./fmt";
import { Icon } from "./icons";
import { Viewer } from "./Viewer";

type Tab = "browse" | "changes" | "docs";

export interface FilesProps {
  node: string;
  sftp: () => Promise<Sftp>;
  /** A folder to show at once, before the node is asked (the terminal's, or the last one here). */
  initialCwd?: string;
  /** The terminal's folder, when it can say (frame 13); "" for an old node. */
  terminalCwd?: () => Promise<string>;
  /** Runs one command on the node (frame 14); absent for an old node. */
  exec?: (cmd: string) => Promise<ExecResult>;
  touch: boolean;
  onClose: () => void;
  /** Puts a path where the typing goes (the input line or the terminal). */
  onInsert: (path: string) => void;
  onNote: (s: string) => void;
}

const cwdKey = (node: string) => `tunn.cwd.${node}`;
const homeKey = (node: string) => `tunn.home.${node}`;
const TAB_KEY = "tunn.files.tab";
const HIDDEN_KEY = "tunn.files.hidden";

/** The folder the panel last opened at, for a synchronous first paint. */
export const lastCwd = (node: string) => localStorage.getItem(cwdKey(node)) || "";

const errText = (e: unknown) =>
  e instanceof SftpError && e.code === NO_SUCH_FILE ? "No such folder" : (e as Error).message || "Failed";

/** True only once `on` has held for `ms`, so a quick load never flashes a spinner. */
function useDelayed(on: boolean, ms = 250): boolean {
  const [shown, setShown] = useState(false);
  useEffect(() => {
    if (!on) {
      setShown(false);
      return;
    }
    const id = window.setTimeout(() => setShown(true), ms);
    return () => window.clearTimeout(id);
  }, [on, ms]);
  return on && shown;
}

/** The node's files: browse folders, find documents, view any file. A sheet on phones, a drawer on desktops. */
export function Files(p: FilesProps) {
  const [tab, setTab] = useState<Tab>(() => {
    const t = localStorage.getItem(TAB_KEY);
    return t === "docs" || t === "changes" ? t : "browse";
  });
  const [home, setHome] = useState(() => localStorage.getItem(homeKey(p.node)) || "");
  const [cwd, setCwd] = useState(p.initialCwd || "");
  const [viewing, setViewing] = useState<string | null>(null);
  const [diff, setDiff] = useState<{ path: string; text: string } | null>(null);
  const [error, setError] = useState("");
  const [closing, setClosing] = useState(false);

  // Where to start: the last folder here, else home.
  useEffect(() => {
    let alive = true;
    p.sftp().then(
      async (s) => {
        const h = await s.realpath(".");
        if (!alive) return;
        setHome(h);
        localStorage.setItem(homeKey(p.node), h);
        // Where the terminal is, then the last folder here, then home.
        const isDir = async (d: string | null) => (d && (await s.stat(d).then(() => true, () => false)) ? d : "");
        const live = p.terminalCwd ? await p.terminalCwd().catch(() => "") : "";
        if (!alive) return;
        const last = localStorage.getItem(cwdKey(p.node));
        setCwd((await isDir(live)) || (await isDir(last)) || h);
      },
      (e) => alive && setError((e as Error).message),
    );
    return () => {
      alive = false;
    };
  }, []);

  useEffect(() => {
    if (cwd) localStorage.setItem(cwdKey(p.node), cwd);
  }, [cwd]);

  const close = () => {
    if (closing) return;
    setClosing(true);
    window.setTimeout(p.onClose, matchMedia("(prefers-reduced-motion: reduce)").matches ? 0 : 180);
  };

  // Esc: the diff, then the viewer, then the panel.
  useLayoutEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      e.preventDefault();
      e.stopPropagation();
      if (diff) setDiff(null);
      else if (viewing) setViewing(null);
      else close();
    };
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  }, [diff, viewing, closing]);

  // Phones: drag the sheet's header down to dismiss it.
  const sheet = useRef<HTMLElement>(null);
  const drag = useRef<{ y: number; dy: number } | null>(null);
  const dragHandlers = p.touch
    ? {
        onPointerDown: (e: PointerEvent) => {
          if ((e.target as Element).closest("button")) return;
          drag.current = { y: e.clientY, dy: 0 };
          (e.currentTarget as HTMLElement).setPointerCapture(e.pointerId);
        },
        onPointerMove: (e: PointerEvent) => {
          const d = drag.current;
          if (!d || !sheet.current) return;
          d.dy = Math.max(0, e.clientY - d.y);
          sheet.current.style.transition = "none";
          sheet.current.style.transform = `translateY(${d.dy}px)`;
        },
        onPointerUp: () => {
          const d = drag.current;
          drag.current = null;
          if (!d || !sheet.current) return;
          sheet.current.style.transition = "";
          sheet.current.style.transform = "";
          if (d.dy > 90) close();
        },
      }
    : {};

  const pick = (t: Tab) => {
    setTab(t);
    localStorage.setItem(TAB_KEY, t);
  };

  const insert = (path: string) => {
    p.onInsert(path);
    close();
  };

  return (
    <div class={"files-layer" + (p.touch ? " sheet" : " drawer") + (closing ? " closing" : "")}>
      <div class="files-scrim" onClick={close} />
      <section class="files" ref={sheet} role="dialog" aria-label={`Files on ${p.node}`}>
        <header class="files-head" {...dragHandlers}>
          {p.touch && <span class="grabber" aria-hidden="true" />}
          <div class="files-title">
            <h2>Files</h2>
            <span class="files-node">{p.node}</span>
          </div>
          <button type="button" class="ib" aria-label="Close files" onClick={close}>
            <Icon name="close" />
          </button>
        </header>
        <div class="seg" role="tablist">
          <button type="button" role="tab" aria-selected={tab === "browse"} onClick={() => pick("browse")}>
            Browse
          </button>
          <button type="button" role="tab" aria-selected={tab === "changes"} onClick={() => pick("changes")}>
            Changes
          </button>
          <button type="button" role="tab" aria-selected={tab === "docs"} onClick={() => pick("docs")}>
            Documents
          </button>
        </div>
        {error ? (
          <div class="files-empty">
            <span class="big-icon">
              <Icon name="folder" />
            </span>
            <p class="bad">{error}</p>
          </div>
        ) : !cwd ? (
          <div class="files-empty">
            <div class="progress">
              <span class="indef" />
            </div>
          </div>
        ) : tab === "browse" ? (
          <Browse {...p} home={home} cwd={cwd} setCwd={setCwd} open={setViewing} insert={insert} />
        ) : tab === "changes" ? (
          <Changes {...p} home={home} root={cwd} open={setViewing} onDiff={setDiff} />
        ) : (
          <Docs {...p} home={home} root={cwd} open={setViewing} />
        )}
      </section>
      {viewing && (
        <Viewer
          path={viewing}
          home={home}
          sftp={p.sftp}
          onClose={() => setViewing(null)}
          onOpen={setViewing}
          onInsert={insert}
          onNote={p.onNote}
        />
      )}
      {diff && (
        <DiffView path={diff.path} text={diff.text} home={home} onClose={() => setDiff(null)} onNote={p.onNote} />
      )}
    </div>
  );
}

const byName = new Intl.Collator(undefined, { numeric: true, sensitivity: "base" });
/** Directories first, then names naturally. */
const sortEntries = (es: Entry[]) => es.sort((a, b) => (a.dir !== b.dir ? (a.dir ? -1 : 1) : byName.compare(a.name, b.name)));

/** Folder listings, so the browse tab opens on the folder the shell is in. */
const BROWSE_TTL = 30_000;
const listings = new Map<string, { at: number; entries: Entry[] }>();

function Browse(
  p: FilesProps & {
    home: string;
    cwd: string;
    setCwd: (d: string) => void;
    open: (path: string) => void;
    insert: (path: string) => void;
  },
) {
  const [entries, setEntries] = useState<Entry[] | null>(null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [hidden, setHidden] = useState(() => localStorage.getItem(HIDDEN_KEY) === "1");
  const [gen, setGen] = useState(0);
  const picker = useRef<HTMLInputElement>(null);
  const list = useRef<HTMLDivElement>(null);
  const crumbs = useRef<HTMLDivElement>(null);
  const loading = useDelayed(busy && !entries);

  useEffect(() => {
    let alive = true;
    setError("");
    const cached = listings.get(p.cwd);
    dbg("browse", "mount", p.cwd, cached ? (fresh(cached.at, BROWSE_TTL) ? "fresh" : "stale") : "miss", "gen", gen);
    if (gen === 0 && cached && fresh(cached.at, BROWSE_TTL)) {
      setEntries(cached.entries);
      setBusy(false);
      return;
    }
    if (cached) setEntries(cached.entries); // show the last listing while it refreshes
    setBusy(true);
    p.sftp()
      .then((s) => s.list(p.cwd))
      .then(
        (es) => {
          if (!alive) return;
          const sorted = sortEntries(es);
          listings.set(p.cwd, { at: Date.now(), entries: sorted });
          setEntries(sorted);
          setBusy(false);
        },
        (e) => {
          if (!alive) return;
          setEntries(null);
          setError(errText(e));
          setBusy(false);
        },
      );
    return () => {
      alive = false;
    };
  }, [p.cwd, gen]);

  // A new folder starts at the top; the breadcrumb shows its end.
  useLayoutEffect(() => {
    list.current?.scrollTo(0, 0);
    crumbs.current?.scrollTo(crumbs.current.scrollWidth, 0);
  }, [p.cwd]);

  const shown = useMemo(() => (entries ?? []).filter((e) => hidden || !e.name.startsWith(".")), [entries, hidden]);
  const hiddenCount = (entries?.length ?? 0) - shown.length;

  // ~ / Projects / tunn.sh, or / usr / local outside home.
  const parts = useMemo(() => {
    const t = tilde(p.cwd, p.home);
    const base = t.startsWith("~") ? p.home : "";
    const segs = (t.startsWith("~") ? t.slice(1) : t).split("/").filter(Boolean);
    const out = [{ label: t.startsWith("~") ? "~" : "/", path: base || "/" }];
    let acc = base;
    for (const s of segs) {
      acc = (acc === "/" ? "" : acc) + "/" + s;
      out.push({ label: s, path: acc });
    }
    return out;
  }, [p.cwd, p.home]);

  async function upload(files: File[]) {
    if (!files.length) return;
    try {
      const s = await p.sftp();
      for (const f of files) {
        const dot = f.name.lastIndexOf(".");
        const [stem, ext] = dot > 0 ? [f.name.slice(0, dot), f.name.slice(dot)] : [f.name, ""];
        // Never replaces a file: name (1).ext, name (2).ext…
        for (let i = 0; ; i++) {
          const name = i ? `${stem} (${i})${ext}` : f.name;
          try {
            await s.write(join(p.cwd, name), f, {
              exclusive: true,
              onProgress: (sent) => p.onNote(`Uploading ${name}… ${Math.round((100 * sent) / (f.size || 1))}%`),
            });
            p.onNote(`Uploaded ${name}`);
            break;
          } catch (e) {
            if (!(e instanceof SftpError) || e.code === NO_SUCH_FILE || i >= 50) throw e;
            if (!(await s.stat(join(p.cwd, name)).then(() => true, () => false))) throw e; // not a name clash
          }
        }
      }
    } catch (e) {
      p.onNote(`Couldn't upload: ${(e as Error).message}`);
    }
    setGen((g) => g + 1);
  }

  return (
    <>
      <div class="files-bar">
        <button
          type="button"
          class="ib"
          aria-label="Up one folder"
          disabled={p.cwd === "/"}
          onClick={() => p.setCwd(dirname(p.cwd))}
        >
          <Icon name="chevron-up" />
        </button>
        <div class="crumbs" ref={crumbs}>
          {parts.map((c, i) => (
            <>
              {i > 0 && <span class="sep">/</span>}
              <button
                type="button"
                class={"crumb" + (i === parts.length - 1 ? " here" : "")}
                aria-label={c.label === "~" ? "Home" : c.label}
                onClick={() => p.setCwd(c.path)}
              >
                {c.label === "~" ? <Icon name="home" /> : c.label}
              </button>
            </>
          ))}
        </div>
        <button
          type="button"
          class="ib"
          aria-label="Insert folder path in terminal"
          title="Insert path in terminal"
          onClick={() => p.insert(p.cwd)}
        >
          <Icon name="terminal" />
        </button>
        <button type="button" class="ib" aria-label="Upload here" title="Upload here" onClick={() => picker.current?.click()}>
          <Icon name="upload" />
        </button>
        <button
          type="button"
          class="ib"
          aria-label={hidden ? "Hide hidden files" : "Show hidden files"}
          aria-pressed={hidden}
          title={hidden ? "Hide hidden files" : "Show hidden files"}
          onClick={() => {
            localStorage.setItem(HIDDEN_KEY, hidden ? "0" : "1");
            setHidden(!hidden);
          }}
        >
          <Icon name={hidden ? "eye" : "eye-off"} />
        </button>
        <input
          ref={picker}
          type="file"
          multiple
          hidden
          onChange={(e) => {
            const fs = Array.from(e.currentTarget.files ?? []);
            e.currentTarget.value = "";
            void upload(fs);
          }}
        />
      </div>
      <div class={"progress thin" + (loading ? "" : " idle")}>
        <span class="indef" />
      </div>
      <div class="files-list" ref={list}>
        {error && (
          <div class="files-empty">
            <p class="bad">{error}</p>
            <button type="button" class="pill" onClick={() => p.setCwd(p.home)}>
              <Icon name="home" /> Home
            </button>
          </div>
        )}
        {entries && !shown.length && (
          <div class="files-empty">
            <p>{hiddenCount ? `Only hidden files (${hiddenCount})` : "Empty folder"}</p>
          </div>
        )}
        {shown.map((e) => (
          <button
            type="button"
            key={e.name}
            class={"row" + (e.name.startsWith(".") ? " dim" : "")}
            onClick={() => (e.dir ? p.setCwd(join(p.cwd, e.name)) : p.open(join(p.cwd, e.name)))}
          >
            <FileIcon entry={e} />
            <span class="row-name">
              {e.name}
              {e.link && <span class="row-link"> ↗</span>}
            </span>
            <span class="row-meta">
              {!e.dir && <span>{size(e.size)}</span>}
              <span class="when">{ago(e.mtime)}</span>
            </span>
            {e.dir && (
              <span class="row-go">
                <Icon name="chevron-right" />
              </span>
            )}
          </button>
        ))}
        {!!hiddenCount && shown.length > 0 && <p class="files-note">{hiddenCount} hidden</p>}
      </div>
    </>
  );
}

function FileIcon({ entry, name }: { entry?: Entry; name?: string }) {
  if (entry?.dir) {
    return (
      <span class="fi folder">
        <Icon name="folder" />
      </span>
    );
  }
  const k = kindOf(entry?.name ?? name ?? "");
  const icon = { md: "file-text", image: "image", code: "file-code", text: "file-text", archive: "file-zip", other: "file" }[k];
  return (
    <span class={"fi " + k}>
      <Icon name={icon} />
    </span>
  );
}

// ── Documents: Markdown under the current folder, newest first ─────────────

interface Doc {
  path: string;
  name: string;
  /** Folder relative to the root ("" = the root itself). */
  dir: string;
  mtime: number;
}

/** Not worth descending into: dependencies, build output, OS folders. */
const SKIP = new Set(
  "node_modules vendor dist build out target coverage __pycache__ venv Library Applications Pictures Movies Music".split(" "),
);
/** The limits a walk keeps, as Ovis's does: a big tree answers with its first slice, marked partial. */
const MAX_ENTRIES = 5000; // folders and Markdown files the walk counts
const MAX_DEPTH = 6;
const MAX_FOLDER = 1000; // Markdown files taken from one folder
const MAX_DOCS = 500; // documents a scan returns
const MAX_MS = 8000; // wall clock, so a slow mount cannot hold the panel
const MD = /\.(?:md|markdown)$/i;

/** How long a prefetched answer stays worth showing without a fresh read. */
const STATUS_TTL = 10_000;
const DOCS_TTL = 60_000;
const fresh = (at: number, ttl: number) => Date.now() - at < ttl;

/** Documents by the folder they were scanned from, so a prefetch serves the panel. */
const scans = new Map<string, { docs: Doc[]; at: number; partial: boolean }>();

interface Status {
  repo: string;
  branch: Branch | null;
  changes: Change[];
}
/** Repo status by the folder it was asked from. */
const statuses = new Map<string, { at: number; data?: Status }>();

/** Repo-wide git status from a folder: the root, the branch, and the changes. */
async function readStatus(exec: (cmd: string) => Promise<ExecResult>, from: string): Promise<Status> {
  // One exec, not two: `rev-parse` prints the repo root, NUL, then the
  // porcelain status. Porcelain paths are relative to the repository root,
  // so every later git call and every file we open is rooted there, not at
  // the folder.
  const r = await exec(statusCmd(from));
  const parsed = parseStatus(r.out);
  if (!parsed) throw new Error(r.out.trim() || "Not a git repository here.");
  if (r.code !== 0) throw new Error(parsed.status.trim() || "git status failed.");
  if (!parsed.repo) throw new Error("Not a git repository here.");
  return { repo: parsed.repo, branch: parseBranch(parsed.status), changes: parseChanges(parsed.status) };
}

/** One Markdown file under root, from its path relative to root. */
function doc(root: string, rel: string, mtime: number): Doc {
  const cut = rel.lastIndexOf("/");
  return { path: join(root, rel), name: cut < 0 ? rel : rel.slice(cut + 1), dir: cut < 0 ? "" : rel.slice(0, cut), mtime };
}

/**
 * A repository answers at once: git lists the files it does not ignore, and
 * only the Markdown are kept and asked their age. Null when the folder is no
 * repository (or git is absent), so the walk runs.
 */
async function gitDocs(
  s: Sftp,
  exec: (cmd: string) => Promise<ExecResult>,
  root: string,
  onProgress: (docs: number) => void,
  alive: () => boolean,
): Promise<{ docs: Doc[]; partial: boolean } | null> {
  let r: ExecResult;
  try {
    r = await exec(gitCmd(root, "ls-files -z -co --exclude-standard"));
  } catch {
    return null;
  }
  if (r.code !== 0) return null;
  const names = r.out.split("\0").filter((n) => n !== "" && MD.test(n));
  const docs: Doc[] = [];
  let i = 0;
  const worker = async () => {
    while (i < names.length && docs.length < MAX_DOCS && alive()) {
      const rel = names[i++];
      const a = await s.stat(join(root, rel)).catch(() => null);
      if (!a) continue;
      docs.push(doc(root, rel, a.mtime ?? 0));
      onProgress(docs.length);
    }
  };
  await Promise.all(Array.from({ length: 6 }, worker));
  return { docs, partial: names.length > docs.length };
}

/**
 * Breadth first under the limits above: only Markdown counts toward the
 * budget, so a folder of other files cannot crowd documents out.
 */
async function walkDocs(
  s: Sftp,
  root: string,
  onProgress: (dirs: number, docs: number) => void,
  alive: () => boolean,
): Promise<{ docs: Doc[]; partial: boolean }> {
  const docs: Doc[] = [];
  const until = Date.now() + MAX_MS;
  let entries = 0;
  let cut = false;
  let level = [root];
  const spent = () => entries >= MAX_ENTRIES || Date.now() >= until || !alive();
  for (let depth = 0; depth <= MAX_DEPTH && level.length; depth++) {
    const next: string[] = [];
    let i = 0;
    const worker = async () => {
      while (i < level.length && !spent()) {
        const dir = level[i++];
        entries++;
        const es = await s.list(dir).catch(() => [] as Entry[]);
        let taken = 0;
        for (const e of es) {
          if (spent()) {
            cut = true;
            break;
          }
          if (e.name.startsWith(".")) continue;
          if (e.dir) {
            if (!e.link && !SKIP.has(e.name)) next.push(join(dir, e.name));
          } else if (MD.test(e.name)) {
            if (taken >= MAX_FOLDER || docs.length >= MAX_DOCS) {
              cut = true;
              continue;
            }
            entries++;
            taken++;
            const rel = dir === root ? e.name : dir.slice(root.length + (root === "/" ? 0 : 1)) + "/" + e.name;
            docs.push(doc(root, rel, e.mtime));
          }
        }
        onProgress(entries, docs.length);
      }
    };
    await Promise.all(Array.from({ length: 6 }, worker));
    level = next;
  }
  return { docs, partial: cut || level.length > 0 || docs.length >= MAX_DOCS };
}

async function scan(
  s: Sftp,
  root: string,
  exec: ((cmd: string) => Promise<ExecResult>) | undefined,
  onProgress: (dirs: number, docs: number) => void,
  alive: () => boolean,
): Promise<{ docs: Doc[]; partial: boolean }> {
  if (exec) {
    const git = await gitDocs(s, exec, root, (n) => onProgress(0, n), alive);
    if (git) return git;
  }
  return walkDocs(s, root, onProgress, alive);
}

/** One scan per folder at a time: a prefetch and the panel share it, progress and all. */
interface ScanJob {
  promise: Promise<{ docs: Doc[]; partial: boolean }>;
  listeners: Set<(s: string) => void>;
  last: string;
}
const jobs = new Map<string, ScanJob>();

function ensureScan(
  s: Sftp,
  root: string,
  exec: ((cmd: string) => Promise<ExecResult>) | undefined,
  onProgress?: (s: string) => void,
): Promise<{ docs: Doc[]; partial: boolean }> {
  let job = jobs.get(root);
  const joining = !!job;
  if (!job) {
    const listeners = new Set<(s: string) => void>();
    const j: ScanJob = { promise: Promise.resolve({ docs: [], partial: false }), listeners, last: "Looking…" };
    const emit = (m: string) => {
      j.last = m;
      for (const l of listeners) l(m);
    };
    j.promise = scan(s, root, exec, (d, n) => emit(`Looked in ${d} folders · ${n} found`), () => true)
      .then((r) => {
        r.docs.sort((a, b) => b.mtime - a.mtime);
        scans.set(root, { docs: r.docs, at: Date.now(), partial: r.partial });
        dbg("scan", "done", root, r.docs.length, r.partial ? "partial" : "");
        return r;
      })
      .finally(() => jobs.delete(root));
    j.promise.catch(() => {}); // a subscriber may attach later
    job = j;
    jobs.set(root, job);
  }
  if (onProgress) {
    job.listeners.add(onProgress);
    onProgress(job.last);
  }
  dbg("scan", joining ? "join" : "start", root);
  return job.promise;
}

/** What the prefetch has warmed, for `window.__tunn.caches()` in the console. */
export const debugCaches = () => ({
  status: [...statuses.keys()],
  docs: [...scans.keys()],
  browse: [...listings.keys()],
  scanning: [...jobs.keys()],
});

/**
 * Warm the caches the files panel reads, before it is opened: the repo status
 * and the documents, in parallel, whether or not the folder is a repository.
 * Called as a terminal's folder moves, so opening the panel shows an answer
 * instead of a wait.
 */
/**
 * Warm the caches the files panel reads, before it is opened: the repo status
 * and the documents, in parallel, whether or not the folder is a repository.
 * Called as a terminal's folder moves, so opening the panel shows an answer
 * instead of a wait.
 */
export async function prefetchRepo(
  exec: (cmd: string) => Promise<ExecResult>,
  sftp: () => Promise<Sftp>,
  from: string,
): Promise<void> {
  dbg("prefetch", "from", from);
  await Promise.all([warmStatus(exec, from), warmFolder(sftp, exec, from)]);
}

async function warmStatus(exec: (cmd: string) => Promise<ExecResult>, from: string): Promise<void> {
  const seen = statuses.get(from);
  if (seen && fresh(seen.at, STATUS_TTL)) {
    dbg("prefetch", "status cached", seen.data?.repo ?? "");
    return;
  }
  for (let attempt = 0; attempt <= 2; attempt++) {
    try {
      const st = await readStatus(exec, from);
      statuses.set(from, { at: Date.now(), data: st });
      dbg("prefetch", "status", st.repo, st.branch?.name ?? "", st.changes.length);
      return;
    } catch (e) {
      const message = (e as Error).message;
      dbg("prefetch", "status failed", message);
      // A terminal that just connected can refuse the first stream: try again.
      if (message !== "not connected" || attempt === 2) return;
      await new Promise((r) => setTimeout(r, 2000));
    }
  }
}

async function warmFolder(sftp: () => Promise<Sftp>, exec: (cmd: string) => Promise<ExecResult>, from: string): Promise<void> {
  const s = await sftp().catch(() => null);
  if (!s) {
    dbg("prefetch", "no sftp");
    return;
  }
  const listing = listings.get(from);
  if (!listing || !fresh(listing.at, BROWSE_TTL)) {
    await s.list(from).then(
      (es) => {
        listings.set(from, { at: Date.now(), entries: sortEntries(es) });
        dbg("prefetch", "browse", from, es.length);
      },
      (e) => dbg("prefetch", "browse failed", (e as Error).message),
    );
  }
  const docs = scans.get(from);
  if (docs && fresh(docs.at, DOCS_TTL)) {
    dbg("prefetch", "docs cached", docs.docs.length);
    return;
  }
  await ensureScan(s, from, exec).catch((e) => dbg("prefetch", "docs failed", (e as Error).message));
}

// ── Changes: git status under the current folder ───────────────────────────

function Changes(
  p: FilesProps & { home: string; root: string; open: (path: string) => void; onDiff: (d: { path: string; text: string }) => void },
) {
  const cached = statuses.get(p.root);
  const [list, setList] = useState<Change[] | null>(cached?.data?.changes ?? null);
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const [gen, setGen] = useState(0);
  const [repo, setRepo] = useState(cached?.data?.repo ?? "");
  const [branch, setBranch] = useState<Branch | null>(cached?.data?.branch ?? null);
  const [opening, setOpening] = useState("");
  const loading = useDelayed(busy && !list);
  const spinning = busy && !!list; // a refresh under content: spin the icon at once

  useEffect(() => {
    if (!p.exec) {
      setList(null);
      setRepo("");
      setBranch(null);
      setError("");
      return;
    }
    dbg("changes", "mount", p.root, cached ? "cached" : "miss", "gen", gen);
    if (gen === 0 && cached && fresh(cached.at, STATUS_TTL)) return;
    let alive = true;
    const exec = p.exec;
    setBusy(true);
    setError("");
    (async () => {
      try {
        const st = await readStatus(exec, p.root);
        if (!alive) return;
        setBusy(false);
        setRepo(st.repo);
        setBranch(st.branch);
        setList(st.changes);
        statuses.set(p.root, { at: Date.now(), data: st });
      } catch (e) {
        if (!alive) return;
        setBusy(false);
        setList(null);
        setRepo("");
        setBranch(null);
        setError((e as Error).message);
      }
    })();
    return () => {
      alive = false;
    };
  }, [p.root, p.exec, gen]);

  async function open(c: Change) {
    if (!p.exec) return;
    const at = repo || p.root;
    if (c.x === "?" && c.y === "?") return p.open(join(at, c.path)); // an untracked file is not in a diff
    setOpening(c.path);
    try {
      const r = await p.exec(gitCmd(at, "diff HEAD --no-color -U3 -- " + shellWord(c.path)));
      p.onDiff({ path: c.path, text: r.out || "(no changes)" });
    } catch (e) {
      p.onDiff({ path: c.path, text: (e as Error).message });
    } finally {
      setOpening("");
    }
  }

  return (
    <>
      {p.exec && (
        <div class="repo-head">
          <span class="repo-branch" title={branch?.upstream ? `${branch.name} → ${branch.upstream}` : branch?.name}>
            <Icon name="branch" />
            <span class="branch">{branch ? branch.name : error ? "—" : "…"}</span>
            {branch && (branch.ahead > 0 || branch.behind > 0) && (
              <span class="track">
                {branch.ahead > 0 ? `↑${branch.ahead}` : ""}
                {branch.behind > 0 ? `↓${branch.behind}` : ""}
              </span>
            )}
          </span>
          <span class="repo-path" title={repo || p.root}>
            {tilde(repo || p.root, p.home)}
          </span>
          <button
            type="button"
            class={"ib" + (spinning ? " busy" : "")}
            aria-label="Look again"
            title="Look again"
            aria-busy={spinning}
            onClick={() => {
              if (busy) return;
              statuses.delete(p.root); // force the next read to ask git, not the cache
              setGen((g) => g + 1);
            }}
          >
            <Icon name="refresh" />
          </button>
        </div>
      )}
      <div class={"progress thin" + (loading ? "" : " idle")}>
        <span class="indef" />
      </div>
      <div class="files-list">
        {!p.exec && (
          <div class="files-empty">
            <span class="big-icon">
              <Icon name="code" />
            </span>
            <p>Changes need a newer node</p>
            <p class="muted small">Restart the node with the current client to see git status.</p>
          </div>
        )}
        {p.exec && error && (
          <div class="files-empty">
            <span class="big-icon">
              <Icon name="code" />
            </span>
            <p class="bad">{error}</p>
            <p class="muted small">Changes lists git status across the repository.</p>
          </div>
        )}
        {p.exec && list && !list.length && (
          <div class="files-empty">
            <span class="big-icon">
              <Icon name="check" />
            </span>
            <p>Nothing changed</p>
            <p class="muted small">The working tree is clean.</p>
          </div>
        )}
        {groupChanges(list ?? []).map((s) => (
          <section key={s.label}>
            <div class="sect">
              <span>{s.label}</span>
              <span class="n">{s.items.length}</span>
            </div>
            {s.items.map((c) => {
              const m = mark(c);
              const dir = dirname(c.path);
              const where = dir === "/" || dir === "." ? "" : dir;
              return (
                <button type="button" key={c.path} class="row change" onClick={() => open(c)}>
                  <span class={"chg " + m}>{m}</span>
                  <span class="row-name">
                    {basename(c.path)}
                    <span class="row-dir">
                      {where}
                      {c.from ? `${where ? " · " : ""}← ${c.from}` : ""}
                    </span>
                  </span>
                  <span class="row-meta">
                    <span class="when">{opening === c.path ? "…" : MARK_WORD[m]}</span>
                  </span>
                </button>
              );
            })}
          </section>
        ))}
      </div>
    </>
  );
}

/** One change's diff, in the same centered dialog the document viewer uses. */
function DiffView(p: {
  path: string;
  text: string;
  home: string;
  onClose: () => void;
  onNote: (s: string) => void;
}) {
  const [copied, setCopied] = useState(false);
  async function copy() {
    try {
      await navigator.clipboard.writeText(p.text);
      setCopied(true);
      p.onNote("Diff copied");
      window.setTimeout(() => setCopied(false), 1500);
    } catch {
      p.onNote("Could not copy");
    }
  }
  return (
    <div class="viewer diff-view" role="dialog" aria-label={`${basename(p.path)} diff`}>
      <header class="viewer-head">
        <button type="button" class="ib" aria-label="Back to changes" onClick={p.onClose}>
          <Icon name="chevron-left" />
        </button>
        <div class="viewer-title">
          <span class="name">{basename(p.path)}</span>
          <span class="sub">{tilde(dirname(p.path), p.home)}</span>
        </div>
        <button type="button" class="ib" aria-label="Copy diff" title="Copy diff" onClick={() => void copy()}>
          <Icon name={copied ? "check" : "copy"} />
        </button>
      </header>
      <div class="viewer-body">
        <div class="diff-body">
          {p.text.split("\n").map((l, i) => (
            <div
              key={i}
              class={
                "dline" +
                (l.startsWith("+") && !l.startsWith("+++") ? " add" : l.startsWith("-") && !l.startsWith("---") ? " del" : l.startsWith("@@") ? " hunk" : "")
              }
            >
              {l === "" ? " " : l}
            </div>
          ))}
        </div>
      </div>
    </div>
  );
}

function Docs(p: FilesProps & { home: string; root: string; open: (path: string) => void }) {
  const cached = scans.get(p.root);
  const [docs, setDocs] = useState<Doc[] | null>(cached?.docs ?? null);
  const [partial, setPartial] = useState(cached?.partial ?? false);
  const [progress, setProgress] = useState("");
  const [busy, setBusy] = useState(false);
  const [filter, setFilter] = useState("");
  const [gen, setGen] = useState(0);
  const loading = useDelayed(busy && !docs);
  const spinning = busy && !!docs; // a rescan under content: spin the icon at once

  useEffect(() => {
    dbg("docs", "mount", p.root, cached ? "cached" : "miss", "gen", gen);
    if (gen === 0 && cached && fresh(cached.at, DOCS_TTL)) return;
    let alive = true;
    setBusy(true);
    setProgress("Looking…");
    p.sftp()
      .then((s) => ensureScan(s, p.root, p.exec, (m) => alive && setProgress(m)))
      .then(
        (r) => {
          if (!alive) return;
          setDocs(r.docs);
          setPartial(r.partial);
          setProgress("");
          setBusy(false);
        },
        (e) => {
          if (!alive) return;
          setBusy(false);
          setProgress((e as Error).message);
        },
      );
    return () => {
      alive = false;
    };
  }, [p.root, gen]);

  const q = filter.trim().toLowerCase();
  const shown = (docs ?? []).filter((d) => !q || (d.dir + "/" + d.name).toLowerCase().includes(q));

  return (
    <>
      <div class="files-bar">
        <span class="files-root" title={p.root}>
          <Icon name="folder" />
          <span>{tilde(p.root, p.home)}</span>
        </span>
        <button
          type="button"
          class={"ib" + (spinning ? " busy" : "")}
          aria-label="Look again"
          title="Look again"
          aria-busy={spinning}
          onClick={() => {
            if (busy) return;
            scans.delete(p.root); // force a fresh scan, not the cached answer
            setGen((g) => g + 1);
          }}
        >
          <Icon name="refresh" />
        </button>
      </div>
      <label class="files-search">
        <Icon name="search" />
        <input
          type="search"
          placeholder="Filter documents"
          value={filter}
          autocomplete="off"
          autocapitalize="off"
          spellcheck={false}
          onInput={(e) => setFilter(e.currentTarget.value)}
        />
      </label>
      <div class={"progress thin" + (loading ? "" : " idle")}>
        <span class="indef" />
      </div>
      <div class="files-list">
        {shown.map((d) => (
          <button type="button" key={d.path} class="row doc" onClick={() => p.open(d.path)}>
            <FileIcon name={d.name} />
            <span class="row-name">
              {d.name}
              {d.dir && <span class="row-dir">{d.dir}</span>}
            </span>
            <span class="row-meta">
              <span class="when">{ago(d.mtime)}</span>
            </span>
          </button>
        ))}
        {docs && !shown.length && (
          <div class="files-empty">
            <span class="big-icon">
              <Icon name="file-text" />
            </span>
            <p>{q ? "No document matches" : `No Markdown under ${basename(p.root) || "/"}`}</p>
            <p class="muted small">Documents lists .md files in the folder you're browsing.</p>
          </div>
        )}
        {(progress || partial) && (
          <p class="files-note">{progress || "Stopped after a few thousand folders: browse into a project for all of it."}</p>
        )}
      </div>
    </>
  );
}
