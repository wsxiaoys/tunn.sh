// The browser half of tunn.sh's ET-style session resume: the TypeScript
// `tunnres!` client that mirrors internal/resume (Cards 1 & 2). A browser
// terminal opens a logical byte stream to the node (the Noise IK session, with
// the nested yamux session inside it); this client keeps that byte stream
// alive across a dropped WebSocket by retaining the bytes it has sent but the
// node has not yet seen, and replaying exactly the missing tail after a
// reattach. The node owns the logical session (PTY, buffers, TTL); the browser
// only reproduces the wire protocol.
//
// Wire (byte-for-byte identical to internal/resume): an 8-byte magic
// "tunnres!" + a 1-byte version, then framed messages (1 type byte, a 4-byte
// big-endian length, then the payload). Reattach authentication is a 1-RTT
// HMAC-SHA256 challenge/response (Web Crypto), so the 32-byte session secret
// never crosses the wire — the relay only ever forwards ciphertext.
import { concat } from "../crypto/bytes";

/** The 8-byte stream prefix that tells a resume stream from a bare one. */
export const MAGIC = Uint8Array.of(0x74, 0x75, 0x6e, 0x6e, 0x72, 0x65, 0x73, 0x21); // "tunnres!"
/** Wire-protocol version, right after the magic. */
export const VERSION = 1;

export const SID_LEN = 16;
export const SECRET_LEN = 32;
export const NONCE_LEN = 32;
export const HMAC_LEN = 32;

// Frame types (mirror internal/resume/proto.go).
export const FRAME_OPEN = 1;
export const FRAME_REATTACH = 2;
export const FRAME_CHALLENGE = 3;
export const FRAME_AUTH = 4;
export const FRAME_OK = 5;
export const FRAME_INVALID = 6;
export const FRAME_DATA = 7;
export const FRAME_PING = 8;
export const FRAME_PONG = 9;
export const FRAME_CLOSE = 10;

// Rejection reasons (frameInvalid payload).
export const REASON_BAD_FRAME = 1;
export const REASON_UNKNOWN_SID = 2;
export const REASON_AUTH_FAIL = 3;
export const REASON_UNRECOV = 4;
export const REASON_FULL = 5;
export const REASON_BUSY = 6;
export const REASON_CLOSED = 7;

const MAX_FRAME_PAYLOAD = 1 << 20;
const MAX_DATA_CHUNK = 32 << 10;

// Client-side caps, matching resume.ClientDefaults(): the browser's outgoing
// replay buffer is client→node (keystrokes), so it is the small pair.
export const CLIENT_MAX_BACKUP = 2 << 20; // 2 MiB
export const CLIENT_DISCONNECT_BUF = 4 << 20; // 4 MiB
export const GRACE_TTL_MS = 15 * 60 * 1000;
export const PING_INTERVAL_MS = 5_000;
export const DEAD_TIMEOUT_MS = 15_000;
export const HANDSHAKE_TIMEOUT_MS = 10_000;
/** Backoff between reconnect attempts; the last entry repeats. */
export const BACKOFF_MS = [200, 500, 1_000, 2_000, 5_000];
/**
 * How long the *first* OPEN waits for the node's OK before the caller decides
 * the node predates resume and falls back to the plain Noise-over-WS path. A
 * resume-capable node answers OPEN within one RTT; an older node reads our
 * bytes as a Noise handshake and stays silent rather than closing, so a close
 * is not a usable signal here.
 */
export const OPEN_PROBE_MS = 3_000;
/** On app wake, how long a probe PING waits for any reply before reconnecting. */
export const WAKE_PROBE_MS = 3_000;

const EMPTY = new Uint8Array(0);

/** Why a resume session ended or a handshake failed. */
export type ResumeErrorCode =
  | "unsupported" // the node never answered the first OPEN: predates resume
  | "retry" // transient handshake failure (drop/timeout/busy): retry with backoff
  | "invalid" // the node rejected the session (unknown sid, auth, unrecoverable)
  | "closed" // the session was closed (peer CLOSE, or a local close)
  | "grace" // the reattach grace window elapsed while detached
  | "fatal"; // a dial-time refusal (offline, revoked, outdated): do not retry

export class ResumeError extends Error {
  constructor(
    message: string,
    readonly code: ResumeErrorCode,
    /** The underlying dial error, when this wraps one (a relay refusal). */
    readonly cause?: unknown,
  ) {
    super(message);
    this.name = "ResumeError";
  }
}

/** One transport to the node's resume listener: a connected, relay-signed WebSocket. */
export interface Duct {
  send(b: Uint8Array<ArrayBuffer>): void;
  close(): void;
  onData?: (b: Uint8Array) => void;
  onClose?: () => void;
}

interface Frame {
  type: number;
  payload: Uint8Array;
}

/** Big-endian u64 of a non-negative JS integer (< 2^53). */
export function u64be(n: number): Uint8Array {
  const b = new Uint8Array(8);
  new DataView(b.buffer).setBigUint64(0, BigInt(n));
  return b;
}

function readU64be(b: Uint8Array, off: number): number {
  return Number(new DataView(b.buffer, b.byteOffset, b.byteLength).getBigUint64(off));
}

/** Encodes one framed message: type byte, 4-byte length, payload. */
export function frame(type: number, payload: Uint8Array): Uint8Array<ArrayBuffer> {
  const out = new Uint8Array(5 + payload.length);
  out[0] = type;
  new DataView(out.buffer).setUint32(1, payload.length);
  out.set(payload, 5);
  return out;
}

/** The fixed prefix every resume stream starts with: magic then version. */
export function preface(): Uint8Array<ArrayBuffer> {
  return concat(MAGIC, Uint8Array.of(VERSION));
}

/**
 * The reattach response: HMAC-SHA256(secret, nonce || sid || peer_recv_offset),
 * byte-identical to internal/resume authMAC. The secret is never sent.
 */
export async function authMAC(
  secret: Uint8Array,
  nonce: Uint8Array,
  sid: Uint8Array,
  peerRecv: number,
): Promise<Uint8Array> {
  const raw = new Uint8Array(secret); // copy into an ArrayBuffer-backed view for Web Crypto
  const key = await crypto.subtle.importKey("raw", raw, { name: "HMAC", hash: "SHA-256" }, false, ["sign"]);
  const msg = concat(nonce, sid, u64be(peerRecv));
  const sig = await crypto.subtle.sign("HMAC", key, msg);
  return new Uint8Array(sig);
}

/** Maps a frameInvalid reason to an error; busy/full are transient retries. */
function invalidFrom(payload: Uint8Array): ResumeError {
  const reason = payload.length === 1 ? payload[0] : 0;
  if (reason === REASON_BUSY || reason === REASON_FULL) {
    return new ResumeError("resume: node busy", "retry");
  }
  return new ResumeError("resume: session rejected", "invalid");
}

/** The bytes a side has sent that it may still need to replay, by absolute offset. */
class ReplayBuffer {
  private buf = new Uint8Array(0);
  private start = 0;

  get startOffset(): number {
    return this.start;
  }
  get end(): number {
    return this.start + this.buf.length;
  }
  size(): number {
    return this.buf.length;
  }
  append(p: Uint8Array): void {
    this.buf = concat(this.buf, p);
  }
  /** A view of the retained bytes from absolute offset off to the end. */
  at(off: number): Uint8Array {
    return this.buf.subarray(off - this.start);
  }
  /** Drops retained bytes below floor (absolute), clamped to [start, end]. */
  trim(floor: number): void {
    if (floor <= this.start) return;
    if (floor > this.end) floor = this.end;
    this.buf = this.buf.subarray(floor - this.start);
    this.start = floor;
    if (this.buf.byteOffset > 0 && this.buf.buffer.byteLength > 2 * this.buf.length + 4096) {
      this.buf = this.buf.slice();
    }
  }
}

export interface ResumeClientOptions {
  /** Opens one fresh, relay-signed transport to the node. */
  dial: () => Promise<Duct>;
  /** Delivers bytes received from the node (the resumed stream's payload). */
  onBytes: (b: Uint8Array) => void;
  /** Called when the session ends or a fatal handshake error occurs. */
  onEnd?: (err: ResumeError) => void;
  /** Reports transport liveness (false while detached and reconnecting). */
  onLink?: (up: boolean) => void;
  sid?: Uint8Array;
  secret?: Uint8Array;
  maxBackup?: number;
  disconnectBuf?: number;
  graceTtlMs?: number;
  backoff?: number[];
  openProbeMs?: number;
  handshakeTimeoutMs?: number;
  pingIntervalMs?: number;
  deadTimeoutMs?: number;
}

/**
 * One browser terminal's resume client. Construct it, call run() to drive the
 * connect/reconnect loop, write() to send local bytes, and it delivers received
 * bytes to onBytes. It survives any number of transport drops; it ends only on
 * a fatal handshake error, a peer CLOSE, the grace TTL, or close().
 */
export class ResumeClient {
  readonly sid: Uint8Array;
  private readonly secret: Uint8Array;
  private readonly dial: () => Promise<Duct>;
  private readonly onBytes: (b: Uint8Array) => void;
  private readonly maxBackup: number;
  private readonly disconnectBuf: number;
  private readonly graceTtlMs: number;
  private readonly backoff: number[];
  private readonly openProbeMs: number;
  private readonly handshakeTimeoutMs: number;
  private readonly pingIntervalMs: number;
  private readonly deadTimeoutMs: number;

  onEnd?: (err: ResumeError) => void;
  onLink?: (up: boolean) => void;

  private readonly out = new ReplayBuffer();
  private sendOffset = 0; // total bytes enqueued by the app
  private sentOffset = 0; // bytes of `out` already written to the transport
  private recvOffset = 0; // total bytes accepted from the node

  private opened = false;
  private connected = false;
  private closed = false;
  private closeErr: ResumeError = new ResumeError("resume: closed", "closed");
  private gen = 0;

  private duct?: Duct;
  private ductClosed = false;
  private inputBuf = new Uint8Array(0);
  private frames: Frame[] = [];
  private pending: Frame[] = [];
  private waiters: Array<() => void> = [];
  private lastRecv = 0;
  private pumping = false;
  private heartbeat?: ReturnType<typeof setInterval>;

  private resolveReady!: () => void;
  private rejectReady!: (e: ResumeError) => void;
  private settledReady = false;
  /** Resolves after the first OPEN is accepted; rejects on a fatal error first. */
  readonly ready: Promise<void>;

  constructor(opts: ResumeClientOptions) {
    this.sid = opts.sid ? opts.sid.slice() : rand(SID_LEN);
    this.secret = opts.secret ? opts.secret.slice() : rand(SECRET_LEN);
    this.dial = opts.dial;
    this.onBytes = opts.onBytes;
    this.maxBackup = opts.maxBackup ?? CLIENT_MAX_BACKUP;
    this.disconnectBuf = opts.disconnectBuf ?? CLIENT_DISCONNECT_BUF;
    this.graceTtlMs = opts.graceTtlMs ?? GRACE_TTL_MS;
    this.backoff = opts.backoff ?? BACKOFF_MS;
    this.openProbeMs = opts.openProbeMs ?? OPEN_PROBE_MS;
    this.handshakeTimeoutMs = opts.handshakeTimeoutMs ?? HANDSHAKE_TIMEOUT_MS;
    this.pingIntervalMs = opts.pingIntervalMs ?? PING_INTERVAL_MS;
    this.deadTimeoutMs = opts.deadTimeoutMs ?? DEAD_TIMEOUT_MS;
    this.onEnd = opts.onEnd;
    this.onLink = opts.onLink;
    this.ready = new Promise<void>((resolve, reject) => {
      this.resolveReady = resolve;
      this.rejectReady = reject;
    });
    // The driver attaches its own handler; ready is also awaited by callers.
    this.ready.catch(() => {});
  }

  /** Whether the resume transport is currently up. */
  get isConnected(): boolean {
    return this.connected;
  }

  /** Bytes the node has received from us so far (for diagnostics/tests). */
  get receivedByPeer(): number {
    return this.sentOffset;
  }
  /** Bytes we have received from the node so far (for diagnostics/tests). */
  get receivedFromPeer(): number {
    return this.recvOffset;
  }
  /** Retained outgoing replay window (for diagnostics/tests). */
  get buffered(): number {
    return this.out.size();
  }

  /**
   * Drives the session: dial, OPEN or REATTACH, serve the transport, and
   * reconnect with backoff until the session is closed. Resolves when the
   * session ends (its error is reported through onEnd, and a fatal error before
   * the first OPEN also rejects ready()).
   */
  async run(): Promise<void> {
    let attempt = 0;
    let graceStart = 0;
    for (;;) {
      if (this.closed) return;

      let duct: Duct;
      try {
        duct = await this.dial();
      } catch (e) {
        if (this.closed) return;
        const fatal = (e as { code?: unknown })?.code !== undefined;
        if (fatal) {
          this.finish(new ResumeError(msgOf(e), "fatal", e));
          return;
        }
        graceStart = await this.pause(attempt, graceStart);
        if (this.closed) return;
        attempt++;
        continue;
      }

      const outcome = await this.serve(duct);
      if (this.closed) return;
      if (outcome.kind === "detach") {
        attempt = 0;
        graceStart = 0;
      } else if (outcome.err.code === "unsupported" || outcome.err.code === "fatal" || outcome.err.code === "invalid" || outcome.err.code === "closed" || outcome.err.code === "grace") {
        this.finish(outcome.err);
        return;
      }
      graceStart = await this.pause(attempt, graceStart);
      if (this.closed) return;
      attempt++;
    }
  }

  /** Waits for the backoff, or the remaining grace window, whichever is first. */
  private async pause(attempt: number, graceStart: number): Promise<number> {
    const now = Date.now();
    if (!graceStart) graceStart = now;
    const graceLeft = this.graceTtlMs - (now - graceStart);
    if (graceLeft <= 0) {
      this.finish(new ResumeError("resume: reattach grace period expired", "grace"));
      return graceStart;
    }
    const wait = Math.min(this.backoffFor(attempt), graceLeft);
    await delay(wait);
    return graceStart;
  }

  private backoffFor(attempt: number): number {
    if (this.backoff.length === 0) return 0;
    return attempt >= this.backoff.length ? this.backoff[this.backoff.length - 1] : this.backoff[attempt];
  }

  /**
   * Handles one transport: handshake, then serve frames until it detaches.
   * Returns {kind:"detach"} when the handshake succeeded and the transport
   * later dropped (a transient, retryable event), or {kind:"fail", err} on a
   * handshake failure.
   */
  private async serve(duct: Duct): Promise<{ kind: "detach" } | { kind: "fail"; err: ResumeError }> {
    const gen = ++this.gen;
    this.duct = duct;
    this.ductClosed = false;
    this.inputBuf = new Uint8Array(0);
    this.frames = [];
    this.pending = [];

    let resolveDone!: () => void;
    const done = new Promise<void>((r) => (resolveDone = r));
    duct.onClose = () => {
      this.ductClosed = true;
      this.signal();
      resolveDone();
    };
    duct.onData = (b) => this.onDuctData(b, gen);

    try {
      if (!this.opened) await this.doOpen(duct);
      else await this.doReattach(duct);
    } catch (e) {
      const err = e instanceof ResumeError ? e : new ResumeError(msgOf(e), "invalid");
      duct.close();
      if (this.duct === duct) this.duct = undefined;
      this.ductClosed = true;
      this.signal();
      return { kind: "fail", err };
    }
    if (this.ductClosed || this.closed) {
      duct.close();
      if (this.duct === duct) this.duct = undefined;
      this.ductClosed = true;
      this.signal();
    }

    this.connected = true;
    this.lastRecv = Date.now();
    this.onLink?.(true);
    this.startHeartbeat(gen);
    void this.serveFrames(gen);
    // Resolve ready only now, so a caller that awaits it sees a connected
    // session and can read/write immediately (a drop before this is a detach,
    // not a handshake failure).
    this.resolveReadyOnce();
    this.pump(gen);

    await done;
    if (this.gen !== gen) return { kind: "detach" };
    this.connected = false;
    this.stopHeartbeat();
    if (this.duct === duct) this.duct = undefined;
    this.ductClosed = true;
    if (!this.closed) this.onLink?.(false);
    return { kind: "detach" };
  }

  private async doOpen(duct: Duct): Promise<void> {
    duct.send(concat(preface(), frame(FRAME_OPEN, concat(this.sid, this.secret))));
    const f = await this.nextFrame(this.openProbeMs);
    if (f.type === FRAME_INVALID) throw invalidFrom(f.payload);
    if (f.type !== FRAME_OK) throw new ResumeError("resume: bad open reply", "unsupported");
    this.opened = true;
    this.sentOffset = this.sendOffset;
  }

  private async doReattach(duct: Duct): Promise<void> {
    const peerRecv = this.recvOffset;
    duct.send(concat(preface(), frame(FRAME_REATTACH, concat(this.sid, u64be(peerRecv)))));
    const ch = await this.nextFrame(this.handshakeTimeoutMs);
    if (ch.type === FRAME_INVALID) throw invalidFrom(ch.payload);
    if (ch.type !== FRAME_CHALLENGE || ch.payload.length !== NONCE_LEN) {
      throw new ResumeError("resume: bad challenge", "invalid");
    }
    const tag = await authMAC(this.secret, ch.payload, this.sid, peerRecv);
    duct.send(frame(FRAME_AUTH, tag));
    const ok = await this.nextFrame(this.handshakeTimeoutMs);
    if (ok.type === FRAME_INVALID) throw invalidFrom(ok.payload);
    if (ok.type !== FRAME_OK || ok.payload.length !== 8) {
      throw new ResumeError("resume: bad reattach reply", "invalid");
    }
    const serverRecv = readU64be(ok.payload, 0);
    if (serverRecv < this.out.startOffset || serverRecv > this.sendOffset) {
      throw new ResumeError("resume: replay window lost", "invalid");
    }
    this.sentOffset = serverRecv;
    this.trimOut();
  }

  /** One frame from the queue, waiting up to timeoutMs. Throws on timeout/close. */
  private async nextFrame(timeoutMs: number): Promise<Frame> {
    const deadline = timeoutMs > 0 ? Date.now() + timeoutMs : Number.POSITIVE_INFINITY;
    for (;;) {
      if (this.frames.length) return this.frames.shift()!;
      if (this.closed) throw this.closeErr;
      if (this.ductClosed) {
        throw new ResumeError("resume: transport closed", this.opened ? "retry" : "unsupported");
      }
      const left = deadline - Date.now();
      if (left <= 0) {
        throw new ResumeError("resume: handshake timed out", this.opened ? "retry" : "unsupported");
      }
      await this.wait(Math.min(left, 250));
    }
  }

  private onDuctData(chunk: Uint8Array, gen: number): void {
    if (gen !== this.gen || this.ductClosed) return;
    this.lastRecv = Date.now();
    this.inputBuf = concat(this.inputBuf, chunk);
    for (;;) {
      if (this.inputBuf.length < 5) break;
      const len = new DataView(this.inputBuf.buffer, this.inputBuf.byteOffset, 5).getUint32(1);
      if (len > MAX_FRAME_PAYLOAD) {
        this.finish(new ResumeError("resume: frame too large", "invalid"));
        return;
      }
      if (this.inputBuf.length < 5 + len) break;
      const type = this.inputBuf[0];
      const payload = this.inputBuf.slice(5, 5 + len);
      this.inputBuf = this.inputBuf.subarray(5 + len);
      this.frames.push({ type, payload });
    }
    this.signal();
  }

  private async serveFrames(gen: number): Promise<void> {
    while (this.gen === gen && !this.closed && !this.ductClosed) {
      if (this.frames.length === 0) {
        await this.wait(250);
        continue;
      }
      const f = this.frames.shift()!;
      switch (f.type) {
        case FRAME_DATA:
          this.recvOffset += f.payload.length;
          this.onBytes(f.payload);
          break;
        case FRAME_PING:
          this.queue(FRAME_PONG, EMPTY);
          break;
        case FRAME_PONG:
          break;
        case FRAME_CLOSE:
          this.finish(new ResumeError("resume: peer closed", "closed"));
          return;
        default:
          break;
      }
    }
  }

  /**
   * Appends local bytes to the outgoing buffer and sends what the transport
   * can take. Bytes are never dropped: if the buffer ever exceeds the
   * disconnect cap (a pathological, fully-stalled session) the session ends
   * rather than growing without bound.
   */
  write(b: Uint8Array): void {
    if (this.closed || b.length === 0) return;
    this.out.append(b);
    this.sendOffset += b.length;
    if (this.out.size() > this.disconnectBuf) {
      this.finish(new ResumeError("resume: outgoing buffer overflow", "closed"));
      return;
    }
    this.pump(this.gen);
  }

  /** Ends the session gracefully: sends a CLOSE frame when connected. */
  close(): void {
    if (this.closed) return;
    if (this.connected) {
      this.queue(FRAME_CLOSE, EMPTY);
      this.pump(this.gen);
    } else {
      this.finish(new ResumeError("resume: closed locally", "closed"));
    }
  }

  /** Severs the current transport as a network drop would, forcing a reattach. */
  sever(): void {
    this.duct?.close();
  }

  /**
   * On app wake (a backgrounded tab, an iOS foreground), verify the transport:
   * if nothing has arrived within the dead timeout it is already stale, and
   * otherwise a probe PING with no reply within WAKE_PROBE_MS severs it so the
   * reconnect loop rebuilds it.
   */
  wake(): void {
    if (this.closed || !this.connected) return;
    if (Date.now() - this.lastRecv > this.deadTimeoutMs) {
      this.sever();
      return;
    }
    const gen = this.gen;
    const before = this.lastRecv;
    this.queue(FRAME_PING, EMPTY);
    setTimeout(() => {
      if (this.gen === gen && this.connected && this.lastRecv === before) this.sever();
    }, WAKE_PROBE_MS);
  }

  private queue(type: number, payload: Uint8Array): void {
    this.pending.push({ type, payload });
    this.pump(this.gen);
  }

  /** Drains queued control frames and the outgoing buffer to the transport. */
  private pump(gen: number): void {
    if (gen !== this.gen || !this.connected || this.pumping || this.closed) return;
    const duct = this.duct;
    if (!duct) return;
    this.pumping = true;
    try {
      while (this.gen === gen && this.connected && !this.ductClosed) {
        const ctrl = this.pending.shift();
        if (ctrl) {
          duct.send(frame(ctrl.type, ctrl.payload));
          if (ctrl.type === FRAME_CLOSE) {
            this.pumping = false;
            this.finish(new ResumeError("resume: closed locally", "closed"));
            return;
          }
          continue;
        }
        if (this.sentOffset >= this.sendOffset) break;
        const avail = this.out.at(this.sentOffset);
        const n = Math.min(avail.length, MAX_DATA_CHUNK);
        duct.send(frame(FRAME_DATA, avail.subarray(0, n)));
        this.sentOffset += n;
        this.trimOut();
      }
    } finally {
      this.pumping = false;
    }
  }

  /** Trims the retained replay window to the last MaxBackup sent bytes. */
  private trimOut(): void {
    if (!this.connected) return;
    const floor = this.sentOffset > this.maxBackup ? this.sentOffset - this.maxBackup : 0;
    this.out.trim(floor);
  }

  private startHeartbeat(gen: number): void {
    this.stopHeartbeat();
    this.heartbeat = setInterval(() => {
      if (this.gen !== gen || !this.connected) return;
      if (Date.now() - this.lastRecv > this.deadTimeoutMs) {
        this.sever();
        return;
      }
      this.queue(FRAME_PING, EMPTY);
    }, this.pingIntervalMs);
  }

  private stopHeartbeat(): void {
    if (this.heartbeat !== undefined) {
      clearInterval(this.heartbeat);
      this.heartbeat = undefined;
    }
  }

  private finish(err: ResumeError): void {
    if (this.closed) return;
    this.closed = true;
    this.closeErr = err;
    this.connected = false;
    this.stopHeartbeat();
    const duct = this.duct;
    this.duct = undefined;
    this.ductClosed = true;
    if (duct) duct.close();
    this.signal();
    if (!this.settledReady) {
      this.settledReady = true;
      this.rejectReady(err);
    }
    this.onEnd?.(err);
  }

  private resolveReadyOnce(): void {
    if (this.settledReady) return;
    this.settledReady = true;
    this.resolveReady();
  }

  private wait(ms: number): Promise<void> {
    return new Promise<void>((resolve) => {
      let done = false;
      const finish = () => {
        if (done) return;
        done = true;
        clearTimeout(t);
        const i = this.waiters.indexOf(finish);
        if (i >= 0) this.waiters.splice(i, 1);
        resolve();
      };
      const t = setTimeout(finish, ms);
      this.waiters.push(finish);
    });
  }

  private signal(): void {
    for (const w of this.waiters.splice(0)) w();
  }
}

function rand(n: number): Uint8Array {
  const b = new Uint8Array(n);
  crypto.getRandomValues(b);
  return b;
}

function delay(ms: number): Promise<void> {
  return new Promise((r) => setTimeout(r, ms));
}

function msgOf(e: unknown): string {
  return e instanceof Error ? e.message : String(e);
}
