import { useEffect, useMemo, useRef, useState } from "preact/hooks";
import { basename, dirname, normalize, type Sftp, SftpError } from "../net/sftp";
import { kindOf, looksBinary, mimeOf, size, tilde } from "./fmt";
import { Icon } from "./icons";

/** Larger files only download. */
const PREVIEW_MAX = 16 << 20;
/** Head bytes sniffed to tell text from binary. */
const SNIFF = 8192;
/** Text past this is cut (a log, say): the browser would crawl. */
const TEXT_MAX = 1 << 20;

type Loaded =
  | { kind: "loading"; got: number; total: number }
  | { kind: "error"; msg: string }
  | { kind: "large"; size: number }
  | { kind: "binary"; size: number }
  | { kind: "image"; url: string; data: Uint8Array }
  | { kind: "text"; text: string; cut: boolean; data: Uint8Array };

export interface ViewerProps {
  path: string;
  home: string;
  sftp: () => Promise<Sftp>;
  onClose: () => void;
  /** A link to another file on the node. */
  onOpen: (path: string) => void;
  onInsert: (path: string) => void;
  onNote: (s: string) => void;
}

/** One file from the node: Markdown rendered, code and text with line numbers, images. */
export function Viewer(p: ViewerProps) {
  const name = basename(p.path);
  const kind = kindOf(name);
  const [st, setSt] = useState<Loaded>({ kind: "loading", got: 0, total: 0 });
  const [source, setSource] = useState(false);
  const [copied, setCopied] = useState(false);

  useEffect(() => {
    let alive = true;
    let url = "";
    setSt({ kind: "loading", got: 0, total: 0 });
    setSource(false);
    (async () => {
      try {
        const s = await p.sftp();
        // Sniff the head first: a binary or oversized file shouldn't be
        // downloaded in full only to be discarded. Images preview, so they
        // skip the sniff and read normally.
        if (kind !== "image") {
          const head = await s.readPrefix(p.path, SNIFF);
          if (!alive) return;
          if (head.size > PREVIEW_MAX) return setSt({ kind: "large", size: head.size });
          if (looksBinary(head.data)) return setSt({ kind: "binary", size: head.size });
        }
        const data = await s.read(p.path, {
          max: PREVIEW_MAX,
          onProgress: (got, total) => alive && setSt({ kind: "loading", got, total }),
        });
        if (!alive) return;
        if (kind === "image") {
          url = URL.createObjectURL(new Blob([data as BlobPart], { type: mimeOf(name) }));
          return setSt({ kind: "image", url, data });
        }
        if (looksBinary(data)) return setSt({ kind: "binary", size: data.length });
        const cut = data.length > TEXT_MAX;
        setSt({ kind: "text", text: new TextDecoder().decode(cut ? data.subarray(0, TEXT_MAX) : data), cut, data });
      } catch (e) {
        if (!alive) return;
        if (e instanceof SftpError && e.message === "too large") {
          const s = await p.sftp();
          const a = await s.stat(p.path).catch(() => ({ size: 0 }));
          return setSt({ kind: "large", size: a.size ?? 0 });
        }
        setSt({ kind: "error", msg: (e as Error).message });
      }
    })();
    return () => {
      alive = false;
      if (url) URL.revokeObjectURL(url);
    };
  }, [p.path]);

  async function copy(text: string) {
    try {
      await navigator.clipboard.writeText(text);
      setCopied(true);
      window.setTimeout(() => setCopied(false), 1500);
    } catch {
      p.onNote("Clipboard not writable here");
    }
  }

  // Phones get the share sheet (Save to Files, AirDrop…); desktops a download.
  async function download() {
    let data: Uint8Array;
    if (st.kind === "image" || st.kind === "text") data = st.data;
    else {
      try {
        const s = await p.sftp();
        p.onNote(`Downloading ${name}…`);
        data = await s.read(p.path, {
          onProgress: (got, total) => p.onNote(`Downloading ${name}… ${Math.round((100 * got) / (total || 1))}%`),
        });
      } catch (e) {
        return p.onNote(`Couldn't download: ${(e as Error).message}`);
      }
    }
    const file = new File([data as BlobPart], name, { type: kind === "image" ? mimeOf(name) : "application/octet-stream" });
    if (matchMedia("(pointer: coarse)").matches && navigator.canShare?.({ files: [file] })) {
      try {
        await navigator.share({ files: [file] });
        return;
      } catch (e) {
        if ((e as Error).name === "AbortError") return;
      }
    }
    const a = document.createElement("a");
    a.href = URL.createObjectURL(file);
    a.download = name;
    a.click();
    window.setTimeout(() => URL.revokeObjectURL(a.href), 10_000);
  }

  const text = st.kind === "text" ? st.text : null;
  const rendered = kind === "md" && !source && text !== null;

  return (
    <div class="viewer" role="dialog" aria-label={name}>
      <header class="viewer-head">
        <button type="button" class="ib" aria-label="Back to files" onClick={p.onClose}>
          <Icon name="chevron-left" />
        </button>
        <div class="viewer-title">
          <span class="name">{name}</span>
          <span class="sub">{tilde(dirname(p.path), p.home)}</span>
        </div>
        {kind === "md" && text !== null && (
          <button
            type="button"
            class="ib"
            aria-label={source ? "Show rendered" : "Show source"}
            title={source ? "Rendered" : "Source"}
            onClick={() => setSource((x) => !x)}
          >
            <Icon name={source ? "book" : "code"} />
          </button>
        )}
        {text !== null && (
          <button type="button" class="ib" aria-label="Copy contents" title="Copy contents" onClick={() => void copy(text)}>
            <Icon name={copied ? "check" : "copy"} />
          </button>
        )}
        <button
          type="button"
          class="ib"
          aria-label="Insert path in terminal"
          title="Insert path in terminal"
          onClick={() => p.onInsert(p.path)}
        >
          <Icon name="terminal" />
        </button>
        <button type="button" class="ib" aria-label="Download" title="Download" onClick={() => void download()}>
          <Icon name="download" />
        </button>
      </header>
      <div class={"viewer-body" + (rendered ? " prose-wrap" : "")}>
        {st.kind === "loading" && (
          <div class="files-empty">
            <div class="progress">
              <span style={{ width: st.total ? `${(100 * st.got) / st.total}%` : "30%" }} class={st.total ? "" : "indef"} />
            </div>
            <p>Loading {st.total ? size(st.total) : ""}</p>
          </div>
        )}
        {st.kind === "error" && (
          <div class="files-empty">
            <p class="bad">{st.msg}</p>
          </div>
        )}
        {(st.kind === "large" || st.kind === "binary") && (
          <div class="files-empty">
            <span class="big-icon">
              <Icon name="file" />
            </span>
            <p>
              {st.kind === "large" ? `Too large to preview · ${size(st.size)}` : `Binary file · ${size(st.size)}`}
            </p>
            <button type="button" class="pill" onClick={() => void download()}>
              <Icon name="download" /> Download
            </button>
          </div>
        )}
        {st.kind === "image" && (
          <div class="viewer-image">
            <img src={st.url} alt={name} />
          </div>
        )}
        {rendered && <Markdown text={text} path={p.path} sftp={p.sftp} onOpen={p.onOpen} onCopy={copy} />}
        {text !== null && !rendered && <Code text={text} />}
        {st.kind === "text" && st.cut && <p class="files-note">Showing the first {size(TEXT_MAX)} of {size(st.data.length)}.</p>}
      </div>
    </div>
  );
}

/** Source with line numbers: two text nodes, cheap for long files. */
function Code({ text }: { text: string }) {
  const lines = useMemo(() => {
    const n = text.split("\n").length - (text.endsWith("\n") ? 1 : 0);
    return Array.from({ length: Math.max(n, 1) }, (_, i) => i + 1).join("\n");
  }, [text]);
  return (
    <div class="code">
      <pre class="gutter" aria-hidden="true">
        {lines}
      </pre>
      <pre class="src">{text}</pre>
    </div>
  );
}

type MarkdownIt = import("markdown-it").default;
let mdPromise: Promise<MarkdownIt> | null = null;

/** markdown-it, loaded on first use. Raw HTML stays text: a README can't script this page. */
function markdown(): Promise<MarkdownIt> {
  mdPromise ??= import("markdown-it").then(({ default: MD }) => {
    const md = new MD({ html: false, linkify: true, typographer: false });
    const esc = md.utils.escapeHtml;
    md.renderer.rules.fence = (tokens, i) => {
      const t = tokens[i];
      const lang = t.info.trim().split(/\s+/)[0] ?? "";
      return (
        `<div class="md-code"><div class="md-code-bar"><span>${esc(lang || "text")}</span>` +
        `<button type="button" class="md-copy" aria-label="Copy code">Copy</button></div>` +
        `<pre><code>${esc(t.content)}</code></pre></div>`
      );
    };
    // Headings get ids for #anchors, like GitHub's.
    md.core.ruler.push("heading_ids", (state) => {
      const seen = new Map<string, number>();
      state.tokens.forEach((t, i) => {
        if (t.type !== "heading_open") return;
        const raw = state.tokens[i + 1]?.content ?? "";
        let id = raw
          .toLowerCase()
          .replace(/[^\p{L}\p{N}\s-]/gu, "")
          .trim()
          .replace(/\s+/g, "-");
        const n = seen.get(id) ?? 0;
        seen.set(id, n + 1);
        if (n) id += `-${n}`;
        t.attrSet("id", id);
      });
    });
    // Tables scroll on their own instead of widening the page.
    md.renderer.rules.table_open = () => '<div class="md-table"><table>';
    md.renderer.rules.table_close = () => "</table></div>";
    // Images: the node's own load over SFTP below; remote ones stay out (no tracking pixels).
    md.renderer.rules.image = (tokens, i) => {
      const t = tokens[i];
      const src = t.attrGet("src") ?? "";
      const alt = esc(t.content);
      if (/^[a-z][a-z0-9+.-]*:/i.test(src) || src.startsWith("//")) return `<span class="md-remote-img">${alt || "image"}</span>`;
      return `<img data-src="${esc(src)}" alt="${alt}">`;
    };
    return md;
  });
  return mdPromise;
}

function Markdown(p: {
  text: string;
  path: string;
  sftp: () => Promise<Sftp>;
  onOpen: (path: string) => void;
  onCopy: (s: string) => void;
}) {
  const box = useRef<HTMLDivElement>(null);
  const [ready, setReady] = useState(false);

  useEffect(() => {
    let alive = true;
    const urls: string[] = [];
    void markdown().then(async (md) => {
      if (!alive || !box.current) return;
      box.current.innerHTML = md.render(p.text);
      setReady(true);
      for (const a of box.current.querySelectorAll<HTMLAnchorElement>("a[href]")) {
        if (/^[a-z][a-z0-9+.-]*:/i.test(a.getAttribute("href") ?? "")) {
          a.target = "_blank";
          a.rel = "noopener noreferrer";
        }
      }
      // The document's own images, from the node.
      const s = await p.sftp();
      for (const img of box.current.querySelectorAll<HTMLImageElement>("img[data-src]")) {
        const src = decodeURI(img.dataset.src ?? "").split(/[?#]/)[0];
        const file = normalize(src.startsWith("/") ? src : dirname(p.path) + "/" + src);
        s.read(file, { max: 8 << 20 }).then(
          (data) => {
            if (!alive) return;
            const url = URL.createObjectURL(new Blob([data as BlobPart], { type: mimeOf(file) }));
            urls.push(url);
            img.src = url;
          },
          () => img.classList.add("broken"),
        );
      }
    });
    return () => {
      alive = false;
      urls.forEach((u) => URL.revokeObjectURL(u));
    };
  }, [p.text]);

  function onClick(e: MouseEvent) {
    const t = e.target as HTMLElement;
    const copyBtn = t.closest(".md-copy");
    if (copyBtn) {
      const code = copyBtn.closest(".md-code")?.querySelector("code")?.textContent ?? "";
      p.onCopy(code);
      copyBtn.textContent = "Copied";
      window.setTimeout(() => (copyBtn.textContent = "Copy"), 1500);
      return;
    }
    const a = t.closest("a");
    const href = a?.getAttribute("href");
    if (!a || !href || /^[a-z][a-z0-9+.-]*:/i.test(href)) return; // external: a new tab
    e.preventDefault();
    if (href.startsWith("#")) {
      box.current?.querySelector(`[id="${CSS.escape(decodeURIComponent(href.slice(1)))}"]`)?.scrollIntoView({ behavior: "smooth" });
      return;
    }
    const rel = decodeURI(href).split(/[?#]/)[0];
    if (rel) p.onOpen(normalize(rel.startsWith("/") ? rel : dirname(p.path) + "/" + rel));
  }

  return <article class={"prose" + (ready ? "" : " pending")} ref={box} onClick={onClick} />;
}
