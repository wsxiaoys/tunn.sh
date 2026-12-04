type MarkdownIt = import("markdown-it").default;
let mdPromise: Promise<MarkdownIt> | null = null;

/** markdown-it, loaded on first use. Raw HTML stays text: a README can't script this page. */
export function markdown(): Promise<MarkdownIt> {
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
