// relay.tunn.sh client: the control socket (sign-in / pairing, live room
// state) and one logical stream to a node (a terminal, files, or exec) over
// the page's shared nested-yamux session (net/mux).
import type { Device } from "../crypto/device";
import { CtrlClient, type TabAction } from "./ctrl";
import type { Mux, MuxStream } from "./mux";
import { hello, parse, send } from "./ws";
import {
  decodeExecData,
  decodeExecExit,
  decodeExit,
  encodeExecID,
  encodeExecRun,
  encodeSize,
  type ErrorCode,
  FrameData,
  FrameError,
  FrameExec,
  FrameExecCancel,
  FrameExecData,
  FrameExecExit,
  FrameExecMux,
  FrameExecRun,
  FrameExit,
  FrameOpen,
  FrameResize,
  FrameSFTP,
  MAX_DATA,
  type Msg,
  PATH_CONTROL,
  type Size,
  type TermState,
} from "../proto/webproto";

export class RelayError extends Error {
  constructor(
    message: string,
    readonly code?: ErrorCode,
  ) {
    super(message);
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

const EMPTY = new Uint8Array(0);
const enc = new TextEncoder();

/**
 * One logical stream to a node: a web terminal, or with "sftp" a file session
 * whose data is SFTP, or an exec / exec mux. It rides one yamux stream of the
 * page's shared mux (net/mux), so terminal, files and exec share one Noise
 * session. When that session dies every stream ends; the owner re-leases.
 */
export class TermSession {
  private stream?: MuxStream;
  private ctrl?: CtrlClient;
  private ctrlReady?: Promise<CtrlClient | null>;
  private closed = false;
  private ended = false;

  constructor(
    mux: Mux,
    private open: Open,
    private h: TermHandlers,
  ) {
    void this.begin(mux);
  }

  private async begin(mux: Mux) {
    let stream: MuxStream;
    try {
      stream = await mux.lease();
    } catch (e) {
      this.fail(e instanceof RelayError ? e : new RelayError((e as Error).message));
      return;
    }
    if (this.closed) return stream.close();
    this.stream = stream;
    stream.onFrame = (type, payload) => this.onFrame(type, payload);
    stream.onClose = () => this.end();
    if (typeof this.open === "string") this.frame(this.open === "sftp" ? FrameSFTP : FrameExecMux, EMPTY);
    else if ("exec" in this.open) this.frame(FrameExec, enc.encode(this.open.exec));
    else {
      this.frame(FrameOpen, encodeSize(this.open));
      this.ctrlReady = this.openCtrl(mux);
    }
    this.h.onReady?.();
  }

  private async openCtrl(mux: Mux): Promise<CtrlClient | null> {
    let stream: MuxStream;
    try {
      stream = await mux.lease();
    } catch {
      return null;
    }
    if (this.closed) {
      stream.close();
      return null;
    }
    const ctrl = new CtrlClient(stream);
    this.ctrl = ctrl;
    return ctrl;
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
    }
  }

  private frame(type: number, payload: Uint8Array) {
    this.stream?.writeFrame(type, payload);
  }

  private fail(e: RelayError) {
    if (this.ended) return;
    this.h.onError?.(e);
    this.end();
  }

  /** Ends the stream and reports it once. */
  private end() {
    if (this.ended) return;
    this.ended = true;
    this.closed = true;
    this.ctrl?.close();
    this.ctrl = undefined;
    this.ctrlReady = undefined;
    this.stream?.close();
    this.h.onClose?.();
  }

  /** The node's TermState snapshot (cwd + stats + muxer + tabs); null when the node is old or busy. */
  async state(): Promise<TermState | null> {
    const ctrl = this.ctrl ?? (this.ctrlReady ? await this.ctrlReady : null);
    return ctrl ? ctrl.state() : null;
  }

  /** Drives a muxer tab action over the ctrl stream and returns the updated TermState, or null. */
  async tabAction(
    action: TabAction,
    opts?: { id?: string; workspace?: string; harness?: string },
  ): Promise<TermState | null> {
    const ctrl = this.ctrl ?? (this.ctrlReady ? await this.ctrlReady : null);
    return ctrl ? ctrl.tabAction(action, opts) : null;
  }

  /** Fetches the coding-agent conversation bound to a tab (or active tab / plain shell). */
  async fetchConversation(opts?: {
    tabId?: string;
    cursor?: string;
    sessionId?: string;
  }): Promise<unknown> {
    const ctrl = this.ctrl ?? (this.ctrlReady ? await this.ctrlReady : null);
    return ctrl ? ctrl.fetchConversation(opts) : null;
  }

  /** Submits a prompt to the coding agent in the active tab (or plain shell). */
  async sendPrompt(text: string, opts?: { tabId?: string }): Promise<unknown> {
    const ctrl = this.ctrl ?? (this.ctrlReady ? await this.ctrlReady : null);
    return ctrl ? ctrl.sendPrompt(text, opts) : null;
  }

  /** The folder the node says this terminal is in; "" when it cannot say (an old node stays silent). */
  cwd(): Promise<string> {
    return this.state().then((s) => s?.cwd ?? "");
  }

  /** A CPU/memory/disk sample for the status bar; null when the node is old or busy. */
  stats(): Promise<SysStats | null> {
    return this.state().then((s) => s?.stats ?? null);
  }

  get ready(): boolean {
    return !!this.stream;
  }

  /** Bytes queued but not yet sent (for backpressure). */
  get buffered(): number {
    return this.stream?.buffered ?? 0;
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
    this.end();
  }
}
