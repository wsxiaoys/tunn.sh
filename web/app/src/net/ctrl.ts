// Browser-side JSON-lines control client over a dedicated FrameCtrl yamux
// stream (mirrors flutter/lib/features/terminal/data/tunn_ctrl_client.dart).
import {
  type AgentStatus,
  FrameCtrl,
  FrameData,
  FramePing,
  FramePong,
  MAX_DATA,
  type TermState,
} from "../proto/webproto";

const EMPTY = new Uint8Array(0);
const enc = new TextEncoder();
const dec = new TextDecoder();

/** Minimal stream interface needed by CtrlClient (MuxStream satisfies it). */
export interface CtrlStream {
  onFrame?: (type: number, payload: Uint8Array) => void;
  onClose?: () => void;
  writeFrame(type: number, payload: Uint8Array): void;
  close(): void;
}

export type TabAction = "select" | "new" | "close";

export interface ConversationFetch {
  available: boolean;
  tab_id?: string;
  harness?: string;
  session_id?: string;
  model?: string;
  status?: AgentStatus;
  cursor?: string;
  reset?: boolean;
  messages?: unknown[];
}

export interface ConversationSend {
  ok: boolean;
  error?: string;
}

interface PendingRequest {
  body: Record<string, string>;
  resolve: (v: Record<string, unknown> | null) => void;
  timer?: ReturnType<typeof setTimeout>;
}

/**
 * Speaks the node's JSON-lines control protocol over one FrameCtrl stream:
 * one request object per line, one response object per line. Requests are
 * serialized one at a time so concurrent callers cannot interleave responses;
 * malformed lines, `{"error":...}` replies, EOF, or timeouts resolve with null
 * and never throw.
 */
export class CtrlClient {
  private readonly queue: PendingRequest[] = [];
  private lineBuf: number[] = [];
  private busy = false;
  private closed = false;
  /** Number of timed-out requests whose late replies must be dropped. */
  private pendingDrops = 0;

  constructor(
    private readonly stream: CtrlStream,
    private readonly requestTimeoutMs = 8000,
  ) {
    stream.onFrame = (type, payload) => this.onFrame(type, payload);
    stream.onClose = () => this.handleClose();
    stream.writeFrame(FrameCtrl, EMPTY);
  }

  /** The active terminal's state snapshot (`{"op":"state"}`); null when unavailable. */
  async state(): Promise<TermState | null> {
    return this.stateOf(await this.request({ op: "state" }));
  }

  /** Runs one tab action (`{"op":"tab",...}`) and returns the updated TermState, or null. */
  async tabAction(
    action: TabAction,
    opts?: { id?: string; workspace?: string; harness?: string },
  ): Promise<TermState | null> {
    const body: Record<string, string> = { op: "tab", action };
    if (opts?.id) body.id = opts.id;
    if (opts?.workspace) body.workspace = opts.workspace;
    if (opts?.harness) body.harness = opts.harness;
    return this.stateOf(await this.request(body));
  }

  /** Fetches the coding-agent conversation bound to a tab (or active tab / plain shell). */
  async fetchConversation(opts?: {
    tabId?: string;
    cursor?: string;
    sessionId?: string;
  }): Promise<ConversationFetch | null> {
    const resp = await this.request({
      op: "conversation",
      action: "fetch",
      tab_id: opts?.tabId ?? "",
      cursor: opts?.cursor ?? "",
      session_id: opts?.sessionId ?? "",
    });
    if (!resp || "error" in resp) return null;
    return resp as unknown as ConversationFetch;
  }

  /** Submits a prompt to the coding agent in the active tab (or plain shell). */
  async sendPrompt(text: string, opts?: { tabId?: string }): Promise<ConversationSend | null> {
    const resp = await this.request({
      op: "conversation",
      action: "send",
      tab_id: opts?.tabId ?? "",
      text,
    });
    if (!resp) return null;
    return resp as unknown as ConversationSend;
  }

  close() {
    this.handleClose();
    this.stream.close();
  }

  private stateOf(resp: Record<string, unknown> | null): TermState | null {
    if (!resp || "error" in resp) return null;
    return resp as unknown as TermState;
  }

  private request(body: Record<string, string>): Promise<Record<string, unknown> | null> {
    if (this.closed) return Promise.resolve(null);
    return new Promise((resolve) => {
      this.queue.push({ body, resolve });
      this.pump();
    });
  }

  private pump() {
    if (this.busy || this.closed || this.queue.length === 0) return;
    this.busy = true;
    const req = this.queue[0];
    req.timer = setTimeout(() => this.onTimeout(req), this.requestTimeoutMs);
    try {
      const bytes = enc.encode(JSON.stringify(req.body) + "\n");
      for (let i = 0; i < bytes.length; i += MAX_DATA) {
        this.stream.writeFrame(FrameData, bytes.subarray(i, i + MAX_DATA));
      }
    } catch {
      this.settle(null);
    }
  }

  private onFrame(type: number, payload: Uint8Array) {
    if (this.closed) return;
    switch (type) {
      case FrameData:
        for (let i = 0; i < payload.length; i++) {
          const b = payload[i];
          if (b === 0x0a) {
            const line = dec.decode(Uint8Array.from(this.lineBuf));
            this.lineBuf = [];
            this.handleLine(line);
          } else {
            this.lineBuf.push(b);
          }
        }
        break;
      case FramePing:
        this.stream.writeFrame(FramePong, EMPTY);
        break;
    }
  }

  private handleLine(line: string) {
    const trimmed = line.trim();
    if (!trimmed) return;
    let decoded: Record<string, unknown> | null = null;
    try {
      const parsed: unknown = JSON.parse(trimmed);
      if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
        decoded = parsed as Record<string, unknown>;
      }
    } catch {
      decoded = null;
    }
    this.settle(decoded);
  }

  private onTimeout(req: PendingRequest) {
    if (this.closed || this.queue.length === 0 || this.queue[0] !== req) return;
    this.queue.shift();
    this.busy = false;
    this.pendingDrops++;
    req.resolve(null);
    this.pump();
  }

  private settle(resp: Record<string, unknown> | null) {
    if (this.closed) return;
    if (this.pendingDrops > 0) {
      this.pendingDrops--;
      this.pump();
      return;
    }
    const req = this.queue.shift();
    if (!req) return;
    if (req.timer !== undefined) clearTimeout(req.timer);
    this.busy = false;
    req.resolve(resp);
    this.pump();
  }

  private handleClose() {
    if (this.closed) return;
    this.closed = true;
    const pending = this.queue.splice(0);
    for (const req of pending) {
      if (req.timer !== undefined) clearTimeout(req.timer);
      req.resolve(null);
    }
  }
}
