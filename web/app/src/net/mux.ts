// One node, one socket: a page-level supervisor that owns a single
// WebSocket → relay → node Noise session, runs one nested yamux client inside
// it, and leases a yamux stream per logical thing (terminal, files, exec).
// The relay is untouched: it still byte-forwards one Noise substream.
//
// The frame protocol is unchanged — each yamux stream is an independent frame
// stream (a 2-byte length, the type byte, then the payload), opened with the
// same first frame the direct Noise session uses.
//
// Since the node gained ET-style session resume (net/resume mirrors
// internal/resume), the Noise + yamux session is carried inside a `tunnres!`
// logical byte stream, so a dropped WebSocket no longer ends the session: the
// resume client replays the missing tail and the SAME yamux session — the
// terminal, the PTY, the scrollback — survives the gap. A node that predates
// resume never answers the first OPEN, so the supervisor falls back to the
// plain Noise-over-WS path for the page.
import { type Session as YamuxSession, type Stream as YamuxStream } from "@stateforward/yamux.ts";
import { concat } from "../crypto/bytes";
import type { Device } from "../crypto/device";
import { RelayError } from "./relay";
import { type Duct, ResumeClient, ResumeError } from "./resume";
import { hello, parse, send } from "./ws";
import { NoiseMux } from "./yamux";
import { PATH_STREAM, type ErrorCode, type Msg } from "../proto/webproto";

const EMPTY = new Uint8Array(0);
/** How long an idle lease waits for the session to come back before giving up. */
const WAIT_MS = 30_000;

/** One frame on a yamux stream: a 2-byte length, the type byte, the payload. */
function frameBytes(type: number, payload: Uint8Array): Uint8Array<ArrayBuffer> {
  const out = new Uint8Array(3 + payload.length);
  new DataView(out.buffer).setUint16(0, 1 + payload.length);
  out[2] = type;
  out.set(payload, 3);
  return out;
}

/**
 * One logical stream on the page's mux: frames in, frames out, over a yamux
 * stream. Reads are pulled off the stream as they arrive; writes are queued in
 * order and backpressure is yamux's window.
 */
export class MuxStream {
  private readonly reader: ReadableStreamDefaultReader<Uint8Array>;
  private readonly writer: WritableStreamDefaultWriter<Uint8Array>;
  private buf: Uint8Array = EMPTY;
  private ended = false;
  private inflight = 0;
  /** One frame arrived (type byte, payload). */
  onFrame?: (type: number, payload: Uint8Array) => void;
  /** The stream ended: a reset, or the whole session went away. */
  onClose?: () => void;

  constructor(private readonly stream: YamuxStream) {
    this.reader = stream.readable.getReader();
    this.writer = stream.writable.getWriter();
    void this.pump();
  }

  private async pump() {
    try {
      for (;;) {
        const { value, done } = await this.reader.read();
        if (done) break;
        if (!value.length) continue;
        this.buf = concat(this.buf, value);
        for (;;) {
          if (this.buf.length < 2) break;
          const n = (this.buf[0] << 8) | this.buf[1];
          if (this.buf.length < 2 + n) break;
          if (n < 1) throw new Error("empty frame");
          const type = this.buf[2];
          const payload = this.buf.slice(3, 2 + n);
          this.buf = this.buf.subarray(2 + n);
          this.onFrame?.(type, payload);
        }
      }
    } catch {
      /* reset or transport error: the stream is over */
    }
    this.finish();
  }

  /** Sends one frame; writes are queued in order. */
  writeFrame(type: number, payload: Uint8Array) {
    if (this.ended) return;
    const b = frameBytes(type, payload);
    this.inflight += b.length;
    this.writer.write(b).then(
      () => (this.inflight -= b.length),
      () => {
        this.inflight -= b.length;
        this.finish();
      },
    );
  }

  /** Bytes queued but not yet handed to yamux (for backpressure). */
  get buffered(): number {
    return this.inflight;
  }

  /** Ends the stream: the node sees a reset and finishes what it was doing. */
  close() {
    if (this.ended) return;
    this.finish();
    void this.stream.reset(new Error("closed")).catch(() => {});
  }

  private finish() {
    if (this.ended) return;
    this.ended = true;
    try {
      this.reader.releaseLock();
    } catch {
      /* already released */
    }
    try {
      this.writer.releaseLock();
    } catch {
      /* already released */
    }
    this.onClose?.();
  }
}

type State = "idle" | "connecting" | "open" | "down" | "fatal";
type Mode = "unknown" | "resume" | "legacy";

/**
 * One page-level mux to one node. It connects lazily, supervises the session,
 * and hands out yamux streams. With resume the Noise + yamux session outlives a
 * dropped WebSocket (the resume client reattaches underneath it); without it
 * (an older node) a closed socket, a failed yamux ping, or a closed session
 * state all count as death, and the supervisor rebuilds with backoff — when the
 * session dies, every leased stream ends and its owner re-leases once the
 * session is back.
 */
export class Mux {
  // Transport state shared by both modes.
  private ws?: WebSocket;
  private nm?: NoiseMux;
  private session?: YamuxSession;
  private state: State = "idle";
  private fatal?: RelayError;
  private retry = 0;
  private timer?: number;
  private pingTimer?: number;
  private waiters: Array<{ resolve: () => void; reject: (e: Error) => void }> = [];
  private disposed = false;

  private mode: Mode = "unknown";
  private started = false;
  private fallingBack = false;
  private rc?: ResumeClient;
  /** Reports whether the resume transport is currently up (for a subtle UX hint). */
  onLinkState?: (up: boolean) => void;

  constructor(
    private readonly relay: string,
    private readonly d: Device,
    private readonly node: string,
    private readonly hostKey: string,
  ) {}

  /** Opens one logical stream (a terminal, files, exec, or exec mux). */
  async lease(): Promise<MuxStream> {
    this.start();
    await this.up();
    const session = this.session;
    if (!session) throw new RelayError("the connection is not ready");
    const stream = await session.openStream({ timeoutMs: 10_000 });
    return new MuxStream(stream);
  }

  /** Drops the session as a network failure would (the browser e2e uses it). */
  kill() {
    if (this.mode === "resume") {
      this.rc?.sever();
      return;
    }
    this.drop(new RelayError("killed"));
  }

  /** Closes for good: the page (node) is going away. */
  close() {
    if (this.disposed) return;
    this.disposed = true;
    window.clearTimeout(this.timer);
    const rc = this.rc;
    this.rc = undefined;
    rc?.close();
    this.teardown();
    const e = new RelayError("closed");
    for (const w of this.waiters.splice(0)) w.reject(e);
  }

  // ── Startup: try resume first, fall back to plain Noise-over-WS ────────────

  private start() {
    if (this.started || this.disposed) return;
    this.started = true;
    this.startResume();
  }

  private startResume() {
    this.mode = "resume";
    this.state = "connecting";
    const rc = new ResumeClient({
      dial: () => this.dial(),
      onBytes: (b) => this.nm?.feed(b),
      onLink: (up) => this.setLink(up),
    });
    this.rc = rc;
    rc.ready.then(
      () => this.beginNoise(rc),
      (err: ResumeError) => {
        if (this.disposed) return;
        if (err.code === "unsupported") return this.fallbackLegacy();
        if (err.code === "fatal") return this.fail(fromResume(err));
        this.endSession(fromResume(err));
      },
    );
    rc.onEnd = (err) => this.resumeEnded(err);
    void rc.run();
  }

  /** The session survived its first OPEN: run the Noise handshake inside it. */
  private beginNoise(rc: ResumeClient) {
    if (this.disposed || this.state === "fatal") return;
    const nm = new NoiseMux(this.d.seed, this.hostKey, (wire) => rc.write(wire));
    this.nm = nm;
    void nm.ready.then(
      () => this.opened(nm.session),
      (e: Error) => this.fail(new RelayError("end-to-end handshake failed: " + e.message)),
    );
  }

  /** A node that never answered the first OPEN predates resume: use the old path. */
  private fallbackLegacy() {
    if (this.disposed || this.fallingBack) return;
    this.fallingBack = true;
    this.mode = "legacy";
    const rc = this.rc;
    this.rc = undefined;
    rc?.close();
    this.setLink(true);
    this.state = "idle";
    this.connectLegacy();
  }

  private resumeEnded(err: ResumeError) {
    if (this.disposed) return;
    if (err.code === "unsupported") return this.fallbackLegacy();
    this.setLink(true);
    if (err.code === "fatal") return this.fail(fromResume(err));
    // invalid / closed / grace: the logical session is gone.
    this.endSession(fromResume(err));
  }

  private setLink(up: boolean) {
    if (this.disposed) return;
    this.onLinkState?.(up);
  }

  // ── Resume-mode transport: a relay-signed WebSocket as a Duct ──────────────

  /** Opens one relay-signed /v1/stream socket and returns it as a resume Duct. */
  private dial(): Promise<Duct> {
    return new Promise<Duct>((resolve, reject) => {
      if (this.disposed) return reject(new RelayError("closed"));
      const ws = new WebSocket(this.relay + PATH_STREAM);
      ws.binaryType = "arraybuffer";
      let settled = false;
      const duct: Duct = {
        send: (b) => {
          if (ws.readyState === WebSocket.OPEN) ws.send(b);
        },
        close: () => {
          try {
            ws.close();
          } catch {
            /* already closed */
          }
        },
      };
      const ok = () => {
        if (!settled) {
          settled = true;
          resolve(duct);
        }
      };
      const bad = (e: Error) => {
        if (!settled) {
          settled = true;
          reject(e);
        }
      };
      ws.onmessage = (ev) => {
        if (typeof ev.data !== "string") {
          duct.onData?.(new Uint8Array(ev.data as ArrayBuffer));
          return;
        }
        const m = parse(ev);
        if (!m) return;
        switch (m.type) {
          case "challenge":
            hello(ws, this.d, m.nonce ?? "");
            send(ws, { type: "open", node: this.node });
            break;
          case "ready":
            ok();
            break;
          case "error":
            bad(new RelayError(m.error ?? "error", m.code as ErrorCode | undefined));
            break;
        }
      };
      ws.onclose = () => {
        duct.onClose?.();
        bad(new RelayError("the connection closed"));
      };
      ws.onerror = () => {
        /* onclose follows */
      };
    });
  }

  // ── Legacy-mode transport (a node without resume) ──────────────────────────

  private connectLegacy() {
    if (this.disposed || this.state === "fatal" || this.state === "connecting" || this.state === "open") return;
    this.state = "connecting";
    const ws = new WebSocket(this.relay + PATH_STREAM);
    ws.binaryType = "arraybuffer";
    this.ws = ws;
    ws.onmessage = (ev) => {
      if (typeof ev.data !== "string") {
        this.nm?.feed(new Uint8Array(ev.data as ArrayBuffer));
        return;
      }
      const m = parse(ev);
      if (!m) return;
      this.onLegacyMessage(ws, m);
    };
    ws.onclose = () => {
      if (this.ws === ws) this.drop(new RelayError("the connection closed"));
    };
    ws.onerror = () => {
      /* onclose follows */
    };
  }

  private onLegacyMessage(ws: WebSocket, m: Msg) {
    switch (m.type) {
      case "challenge":
        hello(ws, this.d, m.nonce ?? "");
        send(ws, { type: "open", node: this.node });
        break;
      case "ready": {
        const nm = new NoiseMux(this.d.seed, this.hostKey, (wire) => ws.send(wire));
        this.nm = nm;
        void nm.ready.then(
          () => this.opened(nm.session),
          (e: Error) => this.fail(new RelayError("end-to-end handshake failed: " + e.message)),
        );
        break;
      }
      case "error":
        this.fail(new RelayError(m.error ?? "error", m.code as ErrorCode | undefined));
        break;
    }
  }

  // ── Session state (shared by both modes) ───────────────────────────────────

  private up(): Promise<void> {
    if (this.state === "open") return Promise.resolve();
    if (this.state === "fatal") return Promise.reject(this.fatal);
    if (this.disposed) return Promise.reject(new RelayError("closed"));
    return new Promise((resolve, reject) => {
      const waiter = { resolve: () => {}, reject };
      const timer = window.setTimeout(() => {
        const i = this.waiters.indexOf(waiter);
        if (i >= 0) this.waiters.splice(i, 1);
        reject(new RelayError("the connection is taking too long"));
      }, WAIT_MS);
      waiter.resolve = () => {
        window.clearTimeout(timer);
        resolve();
      };
      this.waiters.push(waiter);
    });
  }

  private opened(session: YamuxSession) {
    if (this.disposed || this.state === "fatal") return;
    this.session = session;
    this.state = "open";
    this.retry = 0;
    for (const w of this.waiters.splice(0)) w.resolve();
    // With resume, liveness is the resume client's job (it reattaches under the
    // session); the yamux ping would only read as a drop while detached.
    if (this.mode === "legacy") {
      window.clearInterval(this.pingTimer);
      this.pingTimer = window.setInterval(() => this.check(), 25_000);
    }
  }

  /** The session is alive if a yamux ping answers; otherwise rebuild it. */
  private check() {
    const s = this.session;
    if (!s || this.state !== "open") return;
    if (s.state() === "closed") return this.drop(new RelayError("the connection closed"));
    s.ping({ timeoutMs: 10_000 }).catch(() => this.drop(new RelayError("the connection timed out")));
  }

  /** Tears down the Noise session and the transport, if any. */
  private teardown() {
    window.clearInterval(this.pingTimer);
    this.pingTimer = undefined;
    this.nm?.close();
    this.nm = undefined;
    this.session = undefined;
    const ws = this.ws;
    this.ws = undefined;
    if (ws && ws.readyState <= WebSocket.OPEN) ws.close();
  }

  /** A transient failure: rebuild the session, keeping lease waiters alive. */
  private drop(_reason: Error) {
    if (this.disposed || this.state === "fatal" || this.state === "down") return;
    this.teardown();
    this.state = "down";
    const wait = Math.min(1000 * 2 ** this.retry++, 30_000);
    window.clearTimeout(this.timer);
    this.timer = window.setTimeout(() => this.connectLegacy(), wait);
  }

  /** The logical session is over: end every leased stream; the owner re-leases. */
  private endSession(e: RelayError) {
    this.teardown();
    this.state = "down";
    for (const w of this.waiters.splice(0)) w.reject(e);
    // A later lease() starts a fresh session (a new sid/secret), the way the
    // terminal's reattach path expects.
    this.started = false;
    this.fallingBack = false;
    this.mode = "unknown";
    this.rc = undefined;
  }

  /** A fatal failure: the relay refused, or the handshake failed. Don't spin. */
  private fail(e: RelayError) {
    if (this.disposed || this.state === "fatal") return;
    this.teardown();
    this.fatal = e;
    this.state = "fatal";
    for (const w of this.waiters.splice(0)) w.reject(e);
    // Forget it, so a retry builds a fresh session rather than a dead one.
    for (const [k, v] of muxes) if (v === this) muxes.delete(k);
  }
}

/** Maps a resume error onto the relay error the UI already understands. */
function fromResume(err: ResumeError): RelayError {
  if (err.cause instanceof RelayError) return err.cause;
  return new RelayError(err.message);
}

/** Live muxes by relay + node + pinned key, so one serves a page. */
const muxes = new Map<string, Mux>();

/** The page's one mux to a node (shared by terminal, files and exec). */
export function getMux(relay: string, d: Device, node: string, hostKey: string): Mux {
  const key = `${relay}\n${node}\n${hostKey}\n${d.key}`;
  let m = muxes.get(key);
  if (!m) {
    m = new Mux(relay, d, node, hostKey);
    muxes.set(key, m);
  }
  return m;
}

/** Ends the page's mux (its node page is unmounting). */
export function releaseMux(m: Mux) {
  for (const [k, v] of muxes) if (v === m) muxes.delete(k);
  m.close();
}
