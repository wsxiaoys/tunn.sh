// An opt-in trail for the files prefetch: `localStorage.tunn.debug = "1"`
// then reload, and the console shows what warmed, what was reused, and what
// the node answered. Silent otherwise.
export function dbg(topic: string, ...args: unknown[]): void {
  try {
    if (localStorage.getItem("tunn.debug") === "1") console.debug(`tunn:${topic}`, ...args);
  } catch {
    // private mode, no storage: stay quiet
  }
}
