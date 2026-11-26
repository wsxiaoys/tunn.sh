// Attachments (a screenshot for an agent, say): saved on the node over SFTP,
// in a private folder next to the tunn client, swept after a week.
import { join, type Sftp, SftpError } from "./sftp";

/** Relative paths start at the node user's home. */
export const UPLOADS = ".cache/tunn.sh/uploads";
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

/** Creates each missing folder of a relative path; the last one private. */
async function mkdirs(s: Sftp, path: string) {
  const parts = path.split("/");
  for (let i = 1; i <= parts.length; i++) {
    const p = parts.slice(0, i).join("/");
    try {
      await s.mkdir(p);
      if (i === parts.length) await s.chmod(p, 0o700);
    } catch (e) {
      // Exists already (the server says FAILURE): fine if it's a folder.
      if (!(e instanceof SftpError)) throw e;
      await s.stat(p);
    }
  }
}

/** Saves a file under UPLOADS; resolves with its absolute path on the node. */
export async function saveUpload(s: Sftp, f: Blob & { name?: string }, onProgress?: (sent: number) => void) {
  await mkdirs(s, UPLOADS);
  const path = join(UPLOADS, uploadName(f.name || "pasted.png"));
  await s.write(path, f, { exclusive: true, perms: 0o600, onProgress });
  return s.realpath(path);
}

/** Removes uploads older than a week (best effort). */
export async function sweepUploads(s: Sftp, now = Date.now()) {
  const old = now / 1000 - KEEP_DAYS * 86400;
  try {
    for (const e of await s.list(UPLOADS)) {
      if (!e.dir && e.mtime && e.mtime < old) await s.remove(join(UPLOADS, e.name)).catch(() => {});
    }
  } catch {
    // no uploads yet
  }
}
