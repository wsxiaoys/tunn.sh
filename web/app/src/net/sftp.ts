// A small SFTP (v3) client over a node stream: the same file server
// `sftp -J tunn.sh <node>` reaches, end-to-end inside the Noise session.
// Only what the page needs: list, stat, read, write, mkdir, remove, realpath.
import type { Device } from "../crypto/device";
import { getMux } from "./mux";
import { TermSession } from "./relay";

const enc = new TextEncoder();
const dec = new TextDecoder();

// Packet types.
const INIT = 1,
  VERSION = 2,
  OPEN = 3,
  CLOSE = 4,
  READ = 5,
  WRITE = 6,
  FSTAT = 8,
  SETSTAT = 9,
  OPENDIR = 11,
  READDIR = 12,
  REMOVE = 13,
  MKDIR = 14,
  REALPATH = 16,
  STAT = 17,
  RENAME = 18,
  STATUS = 101,
  HANDLE = 102,
  DATA = 103,
  NAME = 104,
  ATTRS = 105;

// Status codes.
export const EOF = 1,
  NO_SUCH_FILE = 2,
  PERMISSION_DENIED = 3;

// Open flags.
const F_READ = 0x01,
  F_WRITE = 0x02,
  F_CREAT = 0x08,
  F_TRUNC = 0x10,
  F_EXCL = 0x20;

// Attribute flags.
const A_SIZE = 0x1,
  A_UIDGID = 0x2,
  A_PERMS = 0x4,
  A_TIMES = 0x8,
  A_EXT = 0x80000000;

/** Bytes per READ / WRITE, and how many may be in flight at once. */
const CHUNK = 32 * 1024;
const WINDOW = 16;

export interface Attrs {
  size?: number;
  perms?: number;
  /** Seconds since the epoch. */
  mtime?: number;
}

export interface Entry {
  name: string;
  /** For a symlink: whether it points at a directory. */
  dir: boolean;
  link: boolean;
  size: number;
  mtime: number;
}

export class SftpError extends Error {
  constructor(
    message: string,
    readonly code: number,
  ) {
    super(message);
  }
}

export const isDir = (a: Attrs) => ((a.perms ?? 0) & 0o170000) === 0o040000;
const isLink = (a: Attrs) => ((a.perms ?? 0) & 0o170000) === 0o120000;

class Writer {
  private chunks: Uint8Array[] = [];
  private n = 0;
  private push(b: Uint8Array) {
    this.chunks.push(b);
    this.n += b.length;
    return this;
  }
  u8(v: number) {
    return this.push(Uint8Array.of(v));
  }
  u32(v: number) {
    const b = new Uint8Array(4);
    new DataView(b.buffer).setUint32(0, v >>> 0);
    return this.push(b);
  }
  u64(v: number) {
    const b = new Uint8Array(8);
    new DataView(b.buffer).setBigUint64(0, BigInt(v));
    return this.push(b);
  }
  str(s: string | Uint8Array) {
    const b = typeof s === "string" ? enc.encode(s) : s;
    return this.u32(b.length).push(b);
  }
  attrs(a: Attrs = {}) {
    let flags = 0;
    if (a.size !== undefined) flags |= A_SIZE;
    if (a.perms !== undefined) flags |= A_PERMS;
    this.u32(flags);
    if (a.size !== undefined) this.u64(a.size);
    if (a.perms !== undefined) this.u32(a.perms);
    return this;
  }
  /** The packet: length, type, then everything written. */
  packet(type: number): Uint8Array {
    const out = new Uint8Array(5 + this.n);
    new DataView(out.buffer).setUint32(0, 1 + this.n);
    out[4] = type;
    let o = 5;
    for (const c of this.chunks) {
      out.set(c, o);
      o += c.length;
    }
    return out;
  }
}

class Reader {
  private o = 0;
  private v: DataView;
  constructor(private b: Uint8Array) {
    this.v = new DataView(b.buffer, b.byteOffset, b.length);
  }
  u32() {
    const x = this.v.getUint32(this.o);
    this.o += 4;
    return x;
  }
  u64() {
    const x = Number(this.v.getBigUint64(this.o));
    this.o += 8;
    return x;
  }
  bytes() {
    const n = this.u32();
    const b = this.b.subarray(this.o, this.o + n);
    this.o += n;
    return b;
  }
  str() {
    return dec.decode(this.bytes());
  }
  attrs(): Attrs {
    const f = this.u32();
    const a: Attrs = {};
    if (f & A_SIZE) a.size = this.u64();
    if (f & A_UIDGID) this.o += 8;
    if (f & A_PERMS) a.perms = this.u32();
    if (f & A_TIMES) {
      this.u32(); // atime
      a.mtime = this.u32();
    }
    if (f & A_EXT) {
      for (let n = this.u32(); n > 0; n--) {
        this.bytes();
        this.bytes();
      }
    }
    return a;
  }
}

interface Reply {
  type: number;
  r: Reader;
}

/** One SFTP session to a node. Requests may run concurrently. */
export class Sftp {
  private rx: Uint8Array[] = [];
  private rxLen = 0;
  private pending = new Map<number, { resolve: (r: Reply) => void; reject: (e: Error) => void }>();
  private nextId = 1;
  private closedWith: Error | null = null;
  /** Called once when the session ends. */
  onClose?: () => void;

  private constructor(private s: TermSession) {}

  /**
   * Opens a file session to a node. A node whose tunn predates web files
   * closes the stream at once: that rejects with a hint to update it.
   */
  static connect(relay: string, d: Device, node: string, hostKey: string): Promise<Sftp> {
    return new Promise((resolve, reject) => {
      let sftp: Sftp | null = null;
      let versioned = false;
      let error = "";
      const s = new TermSession(getMux(relay, d, node, hostKey), "sftp", {
        onReady: () => s.write(new Writer().u32(3).packet(INIT)),
        onData: (b) => {
          if (versioned) return sftp!.receive(b);
          sftp ??= new Sftp(s);
          sftp.buffer(b);
          const p = sftp.nextPacket();
          if (!p) return;
          if (p[0] !== VERSION) {
            s.close();
            return reject(new Error("not an SFTP server"));
          }
          versioned = true;
          resolve(sftp);
          sftp.receive(new Uint8Array(0)); // anything that came along
        },
        onError: (e) => {
          error = e.message;
        },
        onClose: () => {
          if (versioned) return sftp!.closed(new Error(error || "connection closed"));
          reject(
            new Error(
              s.ready
                ? `${node} runs an older tunn: restart it with the current client (ssh tunn.sh connect --daemon | sh) to use files`
                : error || "couldn't connect",
            ),
          );
        },
      });
    });
  }

  private buffer(b: Uint8Array) {
    if (b.length) {
      this.rx.push(b);
      this.rxLen += b.length;
    }
  }

  /** The next whole packet (type byte first), if one has arrived. */
  private nextPacket(): Uint8Array | null {
    if (this.rxLen < 4) return null;
    if (this.rx.length > 1) {
      const all = new Uint8Array(this.rxLen);
      let o = 0;
      for (const c of this.rx) {
        all.set(c, o);
        o += c.length;
      }
      this.rx = [all];
    }
    const buf = this.rx[0];
    const n = new DataView(buf.buffer, buf.byteOffset, 4).getUint32(0);
    if (this.rxLen < 4 + n) return null;
    const p = buf.subarray(4, 4 + n);
    const rest = buf.subarray(4 + n);
    this.rx = rest.length ? [rest] : [];
    this.rxLen = rest.length;
    return p;
  }

  private receive(b: Uint8Array) {
    this.buffer(b);
    for (let p = this.nextPacket(); p; p = this.nextPacket()) {
      if (p.length < 5) continue;
      const r = new Reader(p.subarray(1));
      const id = r.u32();
      const w = this.pending.get(id);
      if (!w) continue;
      this.pending.delete(id);
      w.resolve({ type: p[0], r });
    }
  }

  private closed(e: Error) {
    if (this.closedWith) return;
    this.closedWith = e;
    for (const w of this.pending.values()) w.reject(e);
    this.pending.clear();
    this.onClose?.();
  }

  get alive(): boolean {
    return !this.closedWith;
  }

  close() {
    this.s.close();
    this.closed(new Error("closed"));
  }

  private async req(type: number, body: (w: Writer) => Writer): Promise<Reply> {
    if (this.closedWith) throw this.closedWith;
    // Keep the socket's queue short: terminal-like snappiness, honest progress.
    while (this.s.buffered > 512 * 1024 && !this.closedWith) await new Promise((r) => setTimeout(r, 20));
    const id = this.nextId++;
    const p = new Promise<Reply>((resolve, reject) => this.pending.set(id, { resolve, reject }));
    this.s.write(body(new Writer().u32(id)).packet(type));
    return p;
  }

  /** Throws for a STATUS reply other than OK (and EOF when allowed). */
  private static check(rep: Reply, want: number): Reply | null {
    if (rep.type === want) return rep;
    if (rep.type === STATUS) {
      const code = rep.r.u32();
      if (code === 0 && want === STATUS) return rep;
      if (code === EOF) return null;
      const msg = rep.r.str();
      throw new SftpError(msg || `error ${code}`, code);
    }
    throw new SftpError(`unexpected reply ${rep.type}`, 5);
  }

  private async status(type: number, body: (w: Writer) => Writer) {
    Sftp.check(await this.req(type, body), STATUS);
  }

  private async handle(type: number, body: (w: Writer) => Writer): Promise<Uint8Array> {
    return Sftp.check(await this.req(type, body), HANDLE)!.r.bytes();
  }

  async realpath(path: string): Promise<string> {
    const rep = Sftp.check(await this.req(REALPATH, (w) => w.str(path)), NAME)!;
    rep.r.u32();
    return rep.r.str();
  }

  async stat(path: string): Promise<Attrs> {
    return Sftp.check(await this.req(STAT, (w) => w.str(path)), ATTRS)!.r.attrs();
  }

  async mkdir(path: string) {
    await this.status(MKDIR, (w) => w.str(path).attrs());
  }

  async chmod(path: string, perms: number) {
    await this.status(SETSTAT, (w) => w.str(path).attrs({ perms }));
  }

  async remove(path: string) {
    await this.status(REMOVE, (w) => w.str(path));
  }

  async rename(from: string, to: string) {
    await this.status(RENAME, (w) => w.str(from).str(to));
  }

  /** A directory's entries (no . and ..); symlinks tell whether they lead to a directory. */
  async list(dir: string): Promise<Entry[]> {
    const h = await this.handle(OPENDIR, (w) => w.str(dir));
    const out: Entry[] = [];
    const links: Promise<void>[] = [];
    try {
      for (;;) {
        const rep = Sftp.check(await this.req(READDIR, (w) => w.str(h)), NAME);
        if (!rep) break;
        for (let n = rep.r.u32(); n > 0; n--) {
          const name = rep.r.str();
          rep.r.str(); // longname
          const a = rep.r.attrs();
          if (name === "." || name === "..") continue;
          const e: Entry = { name, dir: isDir(a), link: isLink(a), size: a.size ?? 0, mtime: a.mtime ?? 0 };
          if (e.link) {
            links.push(
              this.stat(join(dir, name)).then(
                (t) => void (e.dir = isDir(t)),
                () => {},
              ),
            );
          }
          out.push(e);
        }
      }
    } finally {
      void this.status(CLOSE, (w) => w.str(h)).catch(() => {});
    }
    await Promise.all(links);
    return out;
  }

  /** The first `n` bytes of a file and its full size — sniff without downloading it all. */
  async readPrefix(path: string, n: number) {
    const h = await this.handle(OPEN, (w) => w.str(path).u32(F_READ).attrs());
    try {
      const size = Sftp.check(await this.req(FSTAT, (w) => w.str(h)), ATTRS)!.r.attrs().size ?? 0;
      const want = Math.min(n, size);
      const parts: Uint8Array[] = [];
      let off = 0;
      while (off < want) {
        const rep = Sftp.check(await this.req(READ, (w) => w.str(h).u64(off).u32(want - off)), DATA);
        const b = rep ? rep.r.bytes() : null;
        if (!b || !b.length) break;
        parts.push(b);
        off += b.length;
      }
      return { data: concat(parts), size };
    } finally {
      void this.status(CLOSE, (w) => w.str(h)).catch(() => {});
    }
  }

  /** A whole file; throws past max bytes. */
  async read(path: string, opts: { max?: number; onProgress?: (got: number, size: number) => void } = {}) {
    const h = await this.handle(OPEN, (w) => w.str(path).u32(F_READ).attrs());
    try {
      const size = Sftp.check(await this.req(FSTAT, (w) => w.str(h)), ATTRS)!.r.attrs().size ?? 0;
      if (opts.max !== undefined && size > opts.max) throw new SftpError("too large", 4);
      const parts: Uint8Array[] = [];
      let got = 0;
      const readAt = async (off: number): Promise<Uint8Array | null> => {
        const rep = Sftp.check(await this.req(READ, (w) => w.str(h).u64(off).u32(CHUNK)), DATA);
        return rep ? rep.r.bytes() : null;
      };
      if (size > 0) {
        // Pipelined: up to WINDOW chunks in flight.
        const chunks = Math.ceil(size / CHUNK);
        let next = 0;
        const worker = async () => {
          for (let i = next++; i < chunks; i = next++) {
            let off = i * CHUNK;
            const end = Math.min(off + CHUNK, size);
            const bufs: Uint8Array[] = [];
            while (off < end) {
              const b = await readAt(off);
              if (!b || !b.length) break; // shrank meanwhile
              bufs.push(b.subarray(0, end - off));
              off += b.length;
            }
            parts[i] = concat(bufs);
            got += parts[i].length;
            opts.onProgress?.(got, size);
          }
        };
        await Promise.all(Array.from({ length: Math.min(WINDOW, chunks) }, worker));
      } else {
        // No size (a pipe, /proc): read to the end.
        for (let off = 0; ; ) {
          const b = await readAt(off);
          if (!b || !b.length) break;
          parts.push(b);
          off += b.length;
          if (opts.max !== undefined && off > opts.max) throw new SftpError("too large", 4);
        }
      }
      return concat(parts);
    } finally {
      void this.status(CLOSE, (w) => w.str(h)).catch(() => {});
    }
  }

  /**
   * Writes a file. exclusive refuses to replace one (the error then has code
   * FAILURE, as the server reports EEXIST); otherwise it is truncated.
   */
  async write(
    path: string,
    data: Blob,
    opts: { exclusive?: boolean; perms?: number; onProgress?: (sent: number) => void } = {},
  ) {
    const flags = F_WRITE | F_CREAT | (opts.exclusive ? F_EXCL : F_TRUNC);
    const h = await this.handle(OPEN, (w) => w.str(path).u32(flags).attrs({ perms: opts.perms ?? 0o644 }));
    try {
      const chunks = Math.ceil(data.size / CHUNK);
      let next = 0;
      let sent = 0;
      const worker = async () => {
        for (let i = next++; i < chunks; i = next++) {
          const off = i * CHUNK;
          const b = new Uint8Array(await data.slice(off, off + CHUNK).arrayBuffer());
          await this.status(WRITE, (w) => w.str(h).u64(off).str(b));
          sent += b.length;
          opts.onProgress?.(sent);
        }
      };
      await Promise.all(Array.from({ length: Math.min(WINDOW / 2, chunks) }, worker));
    } finally {
      await this.status(CLOSE, (w) => w.str(h)).catch(() => {});
    }
  }
}

function concat(parts: Uint8Array[]): Uint8Array {
  if (parts.length === 1) return parts[0];
  const out = new Uint8Array(parts.reduce((n, p) => n + p.length, 0));
  let o = 0;
  for (const p of parts) {
    out.set(p, o);
    o += p.length;
  }
  return out;
}

// POSIX paths, as the node sees them.
export function join(dir: string, name: string): string {
  if (name.startsWith("/")) return name;
  return dir === "/" ? "/" + name : dir.replace(/\/+$/, "") + "/" + name;
}
export function dirname(p: string): string {
  const i = p.replace(/\/+$/, "").lastIndexOf("/");
  return i <= 0 ? "/" : p.slice(0, i);
}
export function basename(p: string): string {
  return p.replace(/\/+$/, "").split("/").pop() || "/";
}
/** Resolves . and .. in an absolute path. */
export function normalize(p: string): string {
  const out: string[] = [];
  for (const part of p.split("/")) {
    if (!part || part === ".") continue;
    if (part === "..") out.pop();
    else out.push(part);
  }
  return "/" + out.join("/");
}
