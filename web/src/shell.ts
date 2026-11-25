import type { Node } from "./proto/webproto";

// Session managers that survive a dropped connection: reconnecting attaches
// to the same session. tunn.sh keeps no terminal state of its own (M3-D1);
// persistence is the muxer's job.
const MUXERS = new Set(["herdr", "tmux", "zellij", "screen", "dtach", "abduco"]);

/** The muxer a node's --shell runs, if any. */
export function muxer(n: Pick<Node, "shell">): string | null {
  const first = n.shell?.trim().split(/\s+/)[0] ?? "";
  const base = first.split("/").pop() ?? "";
  return MUXERS.has(base) ? base : null;
}

/** Short label for the node's shell: the muxer, the custom command, or "login shell". */
export function shellLabel(n: Pick<Node, "shell">): string {
  return muxer(n) ?? (n.shell ? n.shell : "login shell");
}
