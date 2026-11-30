// Attachments (a screenshot for an agent, say): saved on the node over SFTP,
// in a private folder next to the tunn client, swept after a week.
import { join, type Sftp, SftpError } from "./sftp";

/**
 * The uploads root used when the node advertised none. The node resolves its
 * own XDG data dir (honouring `XDG_DATA_HOME` / `TUNN_DATA`) and advertises it
 * in its handshake; a client-side constant cannot, so this is only a fallback.
 * Relative paths start at the node user's home.
 */
export const UPLOADS_FALLBACK = ".local/share/tunn.sh/uploads";

/** The absolute uploads root for a node: the one it advertised, else the fallback. */
export function uploadsRoot(uploads?: string): string {
  return uploads?.trim() || UPLOADS_FALLBACK;
}
const KEEP_DAYS = 7;
const MAX_NAME = 80;

/** A name safe to paste into any shell: [A-Za-z0-9._-], no leading dot, 80 chars at most. */
export function safeName(name: string): string {
  name = name.replace(/\\/g, "/").split("/").pop() ?? "";
  let s = [...name].map((c) => (/[A-Za-z0-9._-]/.test(c) ? c : "_")).join("");
  s = s.replace(/^\.+/, "");
  if (s.length > MAX_NAME) {
    const dot = s.lastIndexOf(".");
    const ext = dot > 0 && s.length - dot <= 10 ? s.slice(dot) : "";
    s = s.slice(0, MAX_NAME - ext.length) + ext;
  }
  return s === "" || s === "_" ? "file" : s;
}

/** 20261126-013637-2e0c12-name.png: sorts by time, never collides. */
export function uploadName(name: string, now = new Date()): string {
  const p = (n: number) => String(n).padStart(2, "0");
  const stamp =
    `${now.getFullYear()}${p(now.getMonth() + 1)}${p(now.getDate())}-` +
    `${p(now.getHours())}${p(now.getMinutes())}${p(now.getSeconds())}`;
  const rand = Array.from(crypto.getRandomValues(new Uint8Array(3)), (b) => b.toString(16).padStart(2, "0")).join("");
  return `${stamp}-${rand}-${safeName(name)}`;
}

/** Creates each missing folder of `path`; the last one private. */
async function mkdirs(s: Sftp, path: string) {
  const parts = path.split("/").filter((p) => p.length > 0);
  let cur = path.startsWith("/") ? "/" : "";
  for (let i = 0; i < parts.length; i++) {
    cur = cur === "" ? parts[i] : cur.replace(/\/+$/, "") + "/" + parts[i];
    try {
      await s.mkdir(cur);
      if (i === parts.length - 1) await s.chmod(cur, 0o700);
    } catch (e) {
      // Exists already (the server says FAILURE): fine if it's a folder.
      if (!(e instanceof SftpError)) throw e;
      await s.stat(cur);
    }
  }
}

/** Saves a file under `root`; resolves with its absolute path on the node. */
export async function saveUpload(s: Sftp, root: string, f: Blob & { name?: string }, onProgress?: (sent: number) => void) {
  await mkdirs(s, root);
  const path = join(root, uploadName(f.name || "pasted.png"));
  await s.write(path, f, { exclusive: true, perms: 0o600, onProgress });
  return s.realpath(path);
}

/** Removes uploads older than a week (best effort). */
export async function sweepUploads(s: Sftp, root: string, now = Date.now()) {
  const old = now / 1000 - KEEP_DAYS * 86400;
  try {
    for (const e of await s.list(root)) {
      if (!e.dir && e.mtime && e.mtime < old) await s.remove(join(root, e.name)).catch(() => {});
    }
  } catch {
    // no uploads yet
  }
}
