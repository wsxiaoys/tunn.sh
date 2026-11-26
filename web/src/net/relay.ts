// relay.tunn.sh client: the control socket (sign-in / pairing, live room
// state) and stream sockets (one Noise web terminal each).
import { fromB64, toB64 } from "../crypto/bytes";
import { type Device, sign } from "../crypto/device";
import {
  type CipherState,
  initiate,
  keyPairFromEd25519,
  openFrame,
  frameWire,
  Reassembler,
  sealFrame,
  x25519FromEd25519,
} from "../crypto/noise";
import { parseAuthorizedKey } from "../crypto/ssh";
import {
  decodeExecData,
  decodeExecExit,
  decodeExit,
  encodeExecID,
  encodeExecRun,
  encodeSize,
  type ErrorCode,
  FrameData,
  FrameCwd,
  FrameError,
  FrameExec,
  FrameExecCancel,
  FrameExecData,
  FrameExecExit,
  FrameExecMux,
  FrameExecRun,
  FrameExit,
  FrameOpen,
  FramePing,
  FrameResize,
  FrameSFTP,
  FrameStats,
  MAX_DATA,
  type Msg,
  PATH_CONTROL,
  PATH_STREAM,
  type Size,
  signInMessage,
} from "../proto/webproto";

export class RelayError extends Error {
  constructor(
    message: string,
    readonly code?: ErrorCode,
  ) {
    super(message);
  }
}

function send(ws: WebSocket, m: Msg) {
  ws.send(JSON.stringify(m));
}

/** Answers the challenge with the device key (signs nonce, our origin, the relay's host). */
function hello(ws: WebSocket, d: Device, nonceB64: string, token?: string, label?: string) {
  const sig = sign(d, signInMessage(fromB64(nonceB64), location.origin, new URL(ws.url).host));
  send(ws, { type: "hello", key: d.key, sig: toB64(sig), token, label });
}

function parse(ev: MessageEvent): Msg | null {
  if (typeof ev.data !== "string") return null;
  try {
    return JSON.parse(ev.data) as Msg;
  } catch {
    return null;
  }
}

export interface ControlHandlers {
  onPending?: (fingerprint: string) => void;
  onWelcome?: (room: string, name: string) => void;
  onRoom?: (m: Msg) => void;
  onError?: (e: RelayError) => void;
  /** The socket ended; failed tells whether a relay error came first. */
  onClose?: (failed: boolean) => void;
}

/** Opens the control socket. With a token, an unknown device pairs. */
export function openControl(
  relay: string,
  d: Device,
  h: ControlHandlers,
  token?: string,
  label?: string,
): { close: () => void } {
  const ws = new WebSocket(relay + PATH_CONTROL);
  let failed = false;
  ws.onmessage = (ev) => {
    const m = parse(ev);
    if (!m) return;
    switch (m.type) {
      case "challenge":
        hello(ws, d, m.nonce ?? "", token, label);
        break;
      case "pending":
        h.onPending?.(m.fingerprint ?? "");
        break;
      case "welcome":
        h.onWelcome?.(m.room ?? "", m.name ?? "");
        break;
      case "room":
        h.onRoom?.(m);
        break;
      case "error":
        failed = true;
        h.onError?.(new RelayError(m.error ?? "error", m.code));
        break;
    }
  };
  ws.onclose = () => h.onClose?.(failed);
  return { close: () => ws.close() };
}

export interface TermHandlers {
  onReady?: () => void;
  onData: (b: Uint8Array) => void;
  onExit?: (code: number) => void;
  /** A command's bytes on an exec mux (id u32 prefix). */
  onExecData?: (p: Uint8Array) => void;
  /** A command's exit code on an exec mux (id u32 then code i32). */
  onExecExit?: (p: Uint8Array) => void;
  onError?: (e: RelayError) => void;
  onClose?: () => void;
}

/** What a stream to a node opens: a terminal of this size, SFTP, one command, or a shared exec mux. */
export type Open = Size | "sftp" | "execmux" | { exec: string };

/** A status-bar sample from the node (percent 0–100; -1 = unknown). */
export interface SysStats {
  cpu: number;
  mem: number;
  disk: number;
}

/**
 * One stream to a node (WebSocket → relay → node, end-to-end Noise inside):
 * a web terminal, or with "sftp" a file session whose data is SFTP.
 */
export class TermSession {
  private ws: WebSocket;
  private send?: CipherState;
  private recv?: CipherState;
  private rx = new Reassembler();
  private ping?: number;
  private closed = false;
  /** One in-flight request per frame type: callers share it, so a poll and the panel cannot race. */
  private req = new Map<number, { p: Promise<Uint8Array | null>; resolve: (v: Uint8Array | null) => void; timer: number }>();

  constructor(
    relay: string,
    d: Device,
    node: string,
    hostKeyLine: string,
    open: Open,
    private h: TermHandlers,
  ) {
    const rs = x25519FromEd25519(parseAuthorizedKey(hostKeyLine));
    const s = keyPairFromEd25519(d.seed);
    const ws = new WebSocket(relay + PATH_STREAM);
    ws.binaryType = "arraybuffer";
    this.ws = ws;
    let hs: ReturnType<typeof initiate> | undefined;

    ws.onmessage = (ev) => {
      if (typeof ev.data !== "string") {
        // Noise bytes.
        for (const msg of this.rx.push(new Uint8Array(ev.data as ArrayBuffer))) {
          try {
            if (!this.recv) {
              const sess = hs!.finish(msg);
              this.send = sess.send;
              this.recv = sess.recv;
              if (typeof open === "string") this.frame(open === "sftp" ? FrameSFTP : FrameExecMux, new Uint8Array(0));
              else if ("exec" in open) this.frame(FrameExec, new TextEncoder().encode(open.exec));
              else this.frame(FrameOpen, encodeSize(open));
              this.ping = window.setInterval(() => this.frame(FramePing, new Uint8Array(0)), 25_000);
              h.onReady?.();
              continue;
            }
            const f = openFrame(this.recv, msg);
            this.onFrame(f.type, f.payload);
          } catch (e) {
            this.fail(new RelayError("end-to-end handshake failed: " + (e as Error).message));
          }
        }
        return;
      }
      const m = parse(ev);
      if (!m) return;
      switch (m.type) {
        case "challenge":
          hello(ws, d, m.nonce ?? "");
          send(ws, { type: "open", node });
          break;
        case "ready":
          hs = initiate(s, rs);
          ws.send(frameWire(hs.msg1));
          break;
        case "error":
          this.fail(new RelayError(m.error ?? "error", m.code));
          break;
      }
    };
    ws.onclose = () => {
      if (!this.recv && !this.closed) {
        // Closed before the handshake finished: the node refused this key
        // (not authorized) or the pinned key is wrong.
        h.onError?.(new RelayError("the node refused the connection"));
      }
      this.cleanup();
      h.onClose?.();
    };
  }

  private onFrame(type: number, p: Uint8Array) {
    switch (type) {
      case FrameData:
        this.h.onData(p);
        break;
      case FrameExit:
        this.h.onExit?.(decodeExit(p));
        this.close();
        break;
      case FrameError:
        this.fail(new RelayError(new TextDecoder().decode(p)));
        break;
      case FrameExecData:
        this.h.onExecData?.(p);
        break;
      case FrameExecExit:
        this.h.onExecExit?.(p);
        break;
      case FrameCwd:
      case FrameStats:
        this.answer(type, p);
        break;
    }
  }

  private frame(type: number, payload: Uint8Array) {
    if (!this.send || this.ws.readyState !== WebSocket.OPEN) return;
    this.ws.send(sealFrame(this.send, type, payload));
  }

  private fail(e: RelayError) {
    if (this.closed) return;
    this.h.onError?.(e);
    this.close();
  }

  private cleanup() {
    if (this.ping) window.clearInterval(this.ping);
    this.ping = undefined;
    for (const t of [...this.req.keys()]) this.answer(t, null);
  }

  /** Asks the node for one frame's reply; null on timeout or an old node. */
  private ask(type: number, ms: number): Promise<Uint8Array | null> {
    if (!this.send) return Promise.resolve(null);
    const cur = this.req.get(type);
    if (cur) return cur.p;
    let resolve!: (v: Uint8Array | null) => void;
    const p = new Promise<Uint8Array | null>((r) => (resolve = r));
    const timer = window.setTimeout(() => this.answer(type, null), ms);
    this.req.set(type, { p, resolve, timer });
    this.frame(type, new Uint8Array(0));
    return p;
  }

  private answer(type: number, payload: Uint8Array | null) {
    const cur = this.req.get(type);
    if (!cur) return;
    this.req.delete(type);
    window.clearTimeout(cur.timer);
    cur.resolve(payload);
  }

  /** The folder the node says this terminal is in; "" when it cannot say (an old node stays silent). */
  cwd(): Promise<string> {
    return this.ask(FrameCwd, 3000).then((p) => (p ? new TextDecoder().decode(p) : ""));
  }

  /** A CPU/memory/disk sample for the status bar; null when the node is old or busy. */
  stats(): Promise<SysStats | null> {
    return this.ask(FrameStats, 8000).then((p) => {
      if (!p || p.length === 0) return null;
      try {
        return JSON.parse(new TextDecoder().decode(p)) as SysStats;
      } catch {
        return null;
      }
    });
  }

  get ready(): boolean {
    return !!this.send;
  }

  /** Bytes queued on the socket, not yet sent (for backpressure). */
  get buffered(): number {
    return this.ws.readyState === WebSocket.OPEN ? this.ws.bufferedAmount : 0;
  }

  write(b: Uint8Array) {
    for (let i = 0; i < b.length; i += MAX_DATA) this.frame(FrameData, b.subarray(i, i + MAX_DATA));
  }

  resize(size: Size) {
    this.frame(FrameResize, encodeSize(size));
  }

  /** Starts one command on an exec mux (a stream opened with "execmux"). */
  execRun(id: number, command: string) {
    this.frame(FrameExecRun, encodeExecRun(id, command));
  }

  /** Cancels one command on an exec mux; the node kills its process group. */
  execCancel(id: number) {
    this.frame(FrameExecCancel, encodeExecID(id));
  }

  close() {
    if (this.closed) return;
    this.closed = true;
    this.cleanup();
    this.ws.close();
  }
}

