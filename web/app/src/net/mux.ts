// One node, one socket: a page-level supervisor that owns a single
// WebSocket → relay → node Noise session, runs one nested yamux client inside
// it, and leases a yamux stream per logical thing (terminal, files, exec).
// The relay is untouched: it still byte-forwards one Noise substream.
//
// The frame protocol is unchanged — each yamux stream is an independent frame
// stream (a 2-byte length, the type byte, then the payload), opened with the
// same first frame the direct Noise session uses.
import { type Session as YamuxSession, type Stream as YamuxStream } from "@stateforward/yamux.ts";
import { concat } from "../crypto/bytes";
import type { Device } from "../crypto/device";
import { RelayError } from "./relay";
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

/**
 * One page-level mux to one node. It connects lazily, supervises the session
 * (a closed socket, a failed yamux ping, or a closed session state all count
 * as death), reconnects with backoff, and hands out yamux streams. When the
 * session dies, every leased stream ends and its owner re-leases once the
 * session is back — one session is one failure domain, so recovery is the
 * supervisor's job, not each caller's.
 */
export class Mux {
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

  constructor(
    private readonly relay: string,
    private readonly d: Device,
    private readonly node: string,
    private readonly hostKey: string,
  ) {}

  /** Opens one logical stream (a terminal, files, exec, or exec mux). */
  async lease(): Promise<MuxStream> {
    if (this.state === "idle") this.connect();
    await this.up();
    const session = this.session;
    if (!session) throw new RelayError("the connection is not ready");
    const stream = await session.openStream({ timeoutMs: 10_000 });
    return new MuxStream(stream);
  }

  /** Drops the session as a network failure would (the browser e2e uses it). */
  kill() {
    this.drop(new RelayError("killed"));
  }

  /** Closes for good: the page (node) is going away. */
  close() {
    if (this.disposed) return;
    this.disposed = true;
    window.clearTimeout(this.timer);
    this.teardown();
    const e = new RelayError("closed");
    for (const w of this.waiters.splice(0)) w.reject(e);
  }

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

  private connect() {
    if (this.disposed || this.state === "fatal") return;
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
      this.onMessage(ws, m);
    };
    ws.onclose = () => {
      if (this.ws === ws) this.drop(new RelayError("the connection closed"));
    };
    ws.onerror = () => {
      /* onclose follows */
    };
  }

  private onMessage(ws: WebSocket, m: Msg) {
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

  private opened(session: YamuxSession) {
    if (this.disposed || this.state === "fatal") return;
    this.session = session;
    this.state = "open";
    this.retry = 0;
    for (const w of this.waiters.splice(0)) w.resolve();
    window.clearInterval(this.pingTimer);
    this.pingTimer = window.setInterval(() => this.check(), 25_000);
  }

  /** The session is alive if a yamux ping answers; otherwise rebuild it. */
  private check() {
    const s = this.session;
    if (!s || this.state !== "open") return;
    if (s.state() === "closed") return this.drop(new RelayError("the connection closed"));
    s.ping({ timeoutMs: 10_000 }).catch(() => this.drop(new RelayError("the connection timed out")));
  }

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
    this.timer = window.setTimeout(() => this.connect(), wait);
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
