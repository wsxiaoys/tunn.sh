// One command on a node, end to end: what `ssh <node> <command>` runs, over
// the relay inside its own Noise session. Commands share one persistent exec
// stream per node, so a burst of git reads pays for one handshake, not one each.
import type { Device } from "../crypto/device";
import { decodeExecData, decodeExecExit } from "../proto/webproto";
import { getMux } from "./mux";
import { TermSession } from "./relay";

export interface ExecResult {
  /** The command's exit code (127 when it could not be run at all). */
  code: number;
  /** Its stdout and stderr, together. */
  out: string;
}

/** How long an idle shared stream waits before it drops. */
const IDLE_MS = 5 * 60_000;

interface Pending {
  dec: TextDecoder;
  out: string[];
  resolve: (r: ExecResult) => void;
  reject: (e: Error) => void;
  timer: number;
}

interface Queued {
  id: number;
  command: string;
}

/**
 * One stream per node carrying many commands at once, each named by an id:
 * the files panel reads git without a Noise handshake per command. Commands
 * run concurrently and interleave, told apart by id.
 */
class ExecMux {
  private s: TermSession;
  private next = 1;
  private pending = new Map<number, Pending>();
  private queue: Queued[] = [];
  private ready = false;
  private dead: Error | null = null;
  private sawExit = false;
  private idle?: number;

  constructor(
    relay: string,
    d: Device,
    node: string,
    hostKey: string,
    private onDead: () => void,
  ) {
    this.s = new TermSession(getMux(relay, d, node, hostKey), "execmux", {
      onReady: () => {
        this.ready = true;
        for (const q of this.queue.splice(0)) this.s.execRun(q.id, q.command);
        this.touch();
      },
      onData: () => {}, // an exec stream never uses plain data frames
      onExecData: (p) => {
        const [id, b] = decodeExecData(p);
        const q = this.pending.get(id);
        if (q) q.out.push(q.dec.decode(b, { stream: true }));
      },
      onExecExit: (p) => {
        const [id, code] = decodeExecExit(p);
        const q = this.pending.get(id);
        if (!q) return;
        this.sawExit = true;
        window.clearTimeout(q.timer);
        this.pending.delete(id);
        q.out.push(q.dec.decode());
        q.resolve({ code, out: q.out.join("") });
        this.touch();
      },
      onError: (e) => this.die(e),
      onClose: () =>
        this.die(
          this.dead ??
            new Error(
              this.sawExit
                ? "connection closed"
                : "the node's tunn is too old for a shared exec stream; restart it with the current client",
            ),
        ),
    });
  }

  get closed(): boolean {
    return !!this.dead;
  }

  run(command: string, ms: number): Promise<ExecResult> {
    if (this.dead) return Promise.reject(this.dead);
    const id = this.next++;
    return new Promise((resolve, reject) => {
      const timer = window.setTimeout(() => {
        if (!this.pending.has(id)) return;
        this.pending.delete(id);
        this.s.execCancel(id);
        reject(new Error("timeout"));
        this.touch();
      }, ms);
      this.pending.set(id, { dec: new TextDecoder(), out: [], resolve, reject, timer });
      if (this.ready) this.s.execRun(id, command);
      else this.queue.push({ id, command });
    });
  }

  private touch() {
    if (this.idle) window.clearTimeout(this.idle);
    if (this.pending.size) return;
    this.idle = window.setTimeout(() => this.dispose(), IDLE_MS);
  }

  private dispose() {
    if (this.dead) return;
    this.dead = new Error("exec stream idle");
    if (this.idle) window.clearTimeout(this.idle);
    this.s.close();
    this.failPending(this.dead);
    this.onDead();
  }

  private die(e: Error) {
    if (this.dead) return;
    this.dead = e;
    if (this.idle) window.clearTimeout(this.idle);
    this.failPending(e);
    this.onDead();
  }

  private failPending(e: Error) {
    for (const q of this.pending.values()) {
      window.clearTimeout(q.timer);
      q.reject(e);
    }
    this.pending.clear();
    this.queue = [];
  }
}

/** Live exec streams by relay + node + pinned key, so one serves a page. */
const muxes = new Map<string, ExecMux>();

/** Runs one command on a node; rejects on an old node, a failed stream, or a timeout. */
export function runExec(
  relay: string,
  d: Device,
  node: string,
  hostKey: string,
  command: string,
  timeoutMs = 5000,
): Promise<ExecResult> {
  const key = `${relay}\n${node}\n${hostKey}\n${d.key}`;
  let mux = muxes.get(key);
  if (!mux || mux.closed) {
    mux = new ExecMux(relay, d, node, hostKey, () => {
      if (muxes.get(key) === mux) muxes.delete(key);
    });
    muxes.set(key, mux);
  }
  return mux.run(command, timeoutMs);
}
