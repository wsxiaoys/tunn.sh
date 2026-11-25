// Small formatters and file kinds for the files panel.

export function size(n: number): string {
  if (n < 1000) return `${n} B`;
  const u = ["KB", "MB", "GB", "TB"];
  let v = n / 1000;
  let i = 0;
  while (v >= 1000 && i < u.length - 1) {
    v /= 1000;
    i++;
  }
  return `${v < 10 ? v.toFixed(1) : Math.round(v)} ${u[i]}`;
}

/** "now", "5m", "3h", "2d", then a date. */
export function ago(sec: number, now = Date.now() / 1000): string {
  if (!sec) return "";
  const d = Math.max(0, now - sec);
  if (d < 60) return "now";
  if (d < 3600) return `${Math.floor(d / 60)}m`;
  if (d < 86400) return `${Math.floor(d / 3600)}h`;
  if (d < 30 * 86400) return `${Math.floor(d / 86400)}d`;
  const t = new Date(sec * 1000);
  const sameYear = t.getFullYear() === new Date(now * 1000).getFullYear();
  return t.toLocaleDateString(undefined, sameYear ? { month: "short", day: "numeric" } : { year: "numeric", month: "short" });
}

export type Kind = "md" | "image" | "code" | "text" | "archive" | "other";

const IMAGE: Record<string, string> = {
  png: "image/png",
  jpg: "image/jpeg",
  jpeg: "image/jpeg",
  gif: "image/gif",
  webp: "image/webp",
  avif: "image/avif",
  bmp: "image/bmp",
  ico: "image/x-icon",
  svg: "image/svg+xml",
  heic: "image/heic",
};
const CODE = new Set(
  (
    "go rs ts tsx js jsx mjs cjs py rb java kt swift c h cc cpp hpp cs php lua sh bash zsh fish " +
    "html css scss json jsonc yaml yml toml xml sql proto graphql vue svelte zig ex exs erl hs ml nix tf"
  ).split(" "),
);
const TEXT = new Set("txt log csv tsv ini conf cfg env lock diff patch".split(" "));
const ARCHIVE = new Set("zip tar gz tgz bz2 xz zst 7z rar dmg pkg deb rpm".split(" "));
const NAMED: Record<string, Kind> = {
  Dockerfile: "code",
  Makefile: "code",
  Justfile: "code",
  LICENSE: "text",
  README: "md",
};

export const ext = (name: string) => {
  const i = name.lastIndexOf(".");
  return i > 0 ? name.slice(i + 1).toLowerCase() : "";
};

export function kindOf(name: string): Kind {
  const e = ext(name);
  if (e === "md" || e === "markdown" || e === "mdx") return "md";
  if (IMAGE[e]) return "image";
  if (CODE.has(e)) return "code";
  if (TEXT.has(e) || name.startsWith(".")) return "text";
  if (ARCHIVE.has(e)) return "archive";
  return NAMED[name] ?? "other";
}

export const mimeOf = (name: string) => IMAGE[ext(name)] ?? "application/octet-stream";

/** Text unless it has a NUL byte early on. */
export function looksBinary(b: Uint8Array): boolean {
  const n = Math.min(b.length, 8192);
  for (let i = 0; i < n; i++) if (b[i] === 0) return true;
  return false;
}

/** ~ for the home directory. */
export function tilde(path: string, home: string): string {
  if (!home || home === "/") return path;
  if (path === home) return "~";
  return path.startsWith(home + "/") ? "~" + path.slice(home.length) : path;
}
