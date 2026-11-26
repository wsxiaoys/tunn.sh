// One command on a node, end to end: what `ssh <node> <command>` runs, over
// the relay inside its own Noise session. Used where a folder walk over SFTP
// would be slower than asking the node itself (git ls-files, say).
import type { Device } from "../crypto/device";
import { TermSession } from "./relay";

export interface ExecResult {
  /** The command's exit code (127 when it could not be run at all). */
  code: number;
  /** Its stdout and stderr, together. */
  out: string;
}

/** Runs one command on a node; rejects on an old node, a failed stream, or a timeout. */
export function runExec(
  relay: string,
  d: Device,
  node: string,
  hostKey: string,
  command: string,
  timeoutMs = 5000,
): Promise<ExecResult> {
  return new Promise((resolve, reject) => {
    const dec = new TextDecoder();
    let out = "";
    let code = 0;
    let failed: string | null = null;
    let settled = false;
    let timer = 0;
    const finish = (result: ExecResult | Error) => {
      if (settled) return;
      settled = true;
      window.clearTimeout(timer);
      if (result instanceof Error) reject(result);
      else resolve(result);
    };
    const s = new TermSession(relay, d, node, hostKey, { exec: command }, {
      onData: (b) => {
        out += dec.decode(b, { stream: true });
      },
      onExit: (c) => {
        code = c;
      },
      onError: (e) => {
        failed = e.message;
      },
      onClose: () => {
        out += dec.decode();
        finish(failed !== null ? new Error(failed) : { code, out });
      },
    });
    timer = window.setTimeout(() => {
      s.close();
      finish(new Error("timeout"));
    }, timeoutMs);
  });
}
