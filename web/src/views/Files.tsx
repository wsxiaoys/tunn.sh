import { useEffect, useLayoutEffect, useMemo, useRef, useState } from "preact/hooks";
import { basename, dirname, type Entry, join, NO_SUCH_FILE, type Sftp, SftpError } from "../net/sftp";
import { ago, kindOf, size, tilde } from "./fmt";
import { Icon } from "./icons";
import { Viewer } from "./Viewer";

type Tab = "browse" | "docs";

export interface FilesProps {
  node: string;
  sftp: () => Promise<Sftp>;
  touch: boolean;
  onClose: () => void;
  /** Puts a path where the typing goes (the input line or the terminal). */
  onInsert: (path: string) => void;
  onNote: (s: string) => void;
}

const cwdKey = (node: string) => `tunn.cwd.${node}`;
const TAB_KEY = "tunn.files.tab";
const HIDDEN_KEY = "tunn.files.hidden";

const errText = (e: unknown) =>
  e instanceof SftpError && e.code === NO_SUCH_FILE ? "No such folder" : (e as Error).message || "Failed";

/** The node's files: browse folders, find documents, view any file. A sheet on phones, a drawer on desktops. */
export function Files(p: FilesProps) {
  const [tab, setTab] = useState<Tab>(() => (localStorage.getItem(TAB_KEY) === "docs" ? "docs" : "browse"));
  const [home, setHome] = useState("");
  const [cwd, setCwd] = useState("");
  const [viewing, setViewing] = useState<string | null>(null);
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
        const last = localStorage.getItem(cwdKey(p.node));
        setCwd(last && (await s.stat(last).then(() => true, () => false)) ? last : h);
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

  // Esc: the viewer first, then the panel.
  useLayoutEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      e.preventDefault();
      e.stopPropagation();
      if (viewing) setViewing(null);
      else close();
    };
    window.addEventListener("keydown", onKey, true);
    return () => window.removeEventListener("keydown", onKey, true);
  }, [viewing, closing]);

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
    </div>
  );
}

const byName = new Intl.Collator(undefined, { numeric: true, sensitivity: "base" });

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

  useEffect(() => {
    let alive = true;
    setBusy(true);
    setError("");
    p.sftp()
      .then((s) => s.list(p.cwd))
      .then(
        (es) => {
          if (!alive) return;
          es.sort((a, b) => (a.dir !== b.dir ? (a.dir ? -1 : 1) : byName.compare(a.name, b.name)));
          setEntries(es);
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
      <div class={"progress thin" + (busy ? "" : " idle")}>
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
const MAX_DIRS = 3000;
const MAX_DEPTH = 8;
const scans = new Map<string, { docs: Doc[]; at: number; partial: boolean }>();

async function scan(
  s: Sftp,
  root: string,
  onProgress: (dirs: number, docs: number) => void,
  alive: () => boolean,
): Promise<{ docs: Doc[]; partial: boolean }> {
  const docs: Doc[] = [];
  let dirs = 0;
  let level = [root];
  for (let depth = 0; depth <= MAX_DEPTH && level.length && alive(); depth++) {
    const next: string[] = [];
    let i = 0;
    const worker = async () => {
      while (i < level.length && dirs < MAX_DIRS && alive()) {
        const dir = level[i++];
        dirs++;
        const es = await s.list(dir).catch(() => [] as Entry[]);
        for (const e of es) {
          if (e.name.startsWith(".")) continue;
          if (e.dir) {
            if (!e.link && !SKIP.has(e.name)) next.push(join(dir, e.name));
          } else if (kindOf(e.name) === "md") {
            const rel = dir === root ? "" : dir.slice(root.length + (root === "/" ? 0 : 1));
            docs.push({ path: join(dir, e.name), name: e.name, dir: rel, mtime: e.mtime });
          }
        }
        onProgress(dirs, docs.length);
      }
    };
    await Promise.all(Array.from({ length: 6 }, worker));
    if (dirs >= MAX_DIRS) return { docs, partial: true };
    level = next;
  }
  return { docs, partial: level.length > 0 };
}

function Docs(p: FilesProps & { home: string; root: string; open: (path: string) => void }) {
  const cached = scans.get(p.root);
  const [docs, setDocs] = useState<Doc[] | null>(cached?.docs ?? null);
  const [partial, setPartial] = useState(cached?.partial ?? false);
  const [progress, setProgress] = useState("");
  const [filter, setFilter] = useState("");
  const [gen, setGen] = useState(0);

  useEffect(() => {
    if (gen === 0 && scans.has(p.root)) return;
    let alive = true;
    setProgress("Looking…");
    p.sftp()
      .then((s) =>
        scan(s, p.root, (d, n) => alive && setProgress(`Looked in ${d} folders · ${n} found`), () => alive),
      )
      .then(
        (r) => {
          if (!alive) return;
          r.docs.sort((a, b) => b.mtime - a.mtime);
          scans.set(p.root, { docs: r.docs, at: Date.now(), partial: r.partial });
          setDocs(r.docs);
          setPartial(r.partial);
          setProgress("");
        },
        (e) => alive && setProgress((e as Error).message),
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
        <button type="button" class="ib" aria-label="Look again" title="Look again" onClick={() => setGen((g) => g + 1)}>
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
      <div class={"progress thin" + (progress && !docs ? "" : " idle")}>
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
