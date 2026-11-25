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
  decodeExit,
  decodeFileMsg,
  encodeFileMsg,
  encodeFileStart,
  encodeSize,
  type ErrorCode,
  FrameData,
  FrameError,
  FrameExit,
  FrameFileData,
  FrameFileDone,
  FrameFileEnd,
  FrameFileFail,
  FrameFileStart,
  FrameOpen,
  FramePing,
  FrameResize,
  MAX_DATA,
  MAX_FILE,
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
  onError?: (e: RelayError) => void;
  onClose?: () => void;
}

/** One web terminal: WebSocket → relay → node, end-to-end Noise inside. */
export class TermSession {
  private ws: WebSocket;
  private send?: CipherState;
  private recv?: CipherState;
  private rx = new Reassembler();
  private ping?: number;
  private closed = false;
  private uploads = new Map<number, { resolve: (path: string) => void; reject: (e: Error) => void; timer: number }>();
  private nextUpload = 1;

  constructor(
    relay: string,
    d: Device,
    node: string,
    hostKeyLine: string,
    size: Size,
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
              this.frame(FrameOpen, encodeSize(size));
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
      case FrameFileDone:
      case FrameFileFail: {
        const { id, payload } = decodeFileMsg(p);
        const u = this.uploads.get(id);
        if (!u) break;
        this.uploads.delete(id);
        window.clearTimeout(u.timer);
        const text = new TextDecoder().decode(payload);
        if (type === FrameFileDone) u.resolve(text);
        else u.reject(new Error(text));
        break;
      }
    }
  }

  /**
   * Sends a file to the node, end-to-end like the terminal's input; resolves
   * with the path the node saved it at. A node that never answers runs a tunn
   * from before uploads (it ignores the frames).
   */
  async upload(name: string, data: Uint8Array, onProgress?: (sent: number) => void): Promise<string> {
    if (!this.send) throw new Error("not connected");
    if (data.length > MAX_FILE) throw new Error(`too large (max ${MAX_FILE >> 20} MB)`);
    const id = this.nextUpload++;
    const done = new Promise<string>((resolve, reject) => {
      this.uploads.set(id, { resolve, reject, timer: 0 });
    });
    this.frame(FrameFileStart, encodeFileStart(id, data.length, name));
    const chunk = MAX_DATA - 4;
    for (let i = 0; i < data.length; i += chunk) {
      // Keep the socket's buffer small: terminal keys stay snappy, progress is real.
      while (this.ws.bufferedAmount > 256 * 1024) {
        if (this.closed) throw new Error("connection closed");
        await new Promise((r) => setTimeout(r, 30));
      }
      if (!this.uploads.has(id)) break; // the node refused it already
      this.frame(FrameFileData, encodeFileMsg(id, data.subarray(i, i + chunk)));
      onProgress?.(Math.min(i + chunk, data.length));
    }
    this.frame(FrameFileEnd, encodeFileMsg(id));
    const u = this.uploads.get(id);
    if (u) {
      u.timer = window.setTimeout(() => {
        this.uploads.delete(id);
        u.reject(new Error("the node didn't answer: update tunn there to attach files"));
      }, 20_000);
    }
    return done;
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
    for (const u of this.uploads.values()) {
      window.clearTimeout(u.timer);
      u.reject(new Error("connection closed"));
    }
    this.uploads.clear();
  }

  get ready(): boolean {
    return !!this.send;
  }

  write(b: Uint8Array) {
    for (let i = 0; i < b.length; i += MAX_DATA) this.frame(FrameData, b.subarray(i, i + MAX_DATA));
  }

  resize(size: Size) {
    this.frame(FrameResize, encodeSize(size));
  }

  close() {
    if (this.closed) return;
    this.closed = true;
    this.cleanup();
    this.ws.close();
  }
}

