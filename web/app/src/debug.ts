// A tiny opt-in trail for the files prefetch: open the app with `?debug=1`
// (remembered in localStorage, so it covers the first line of a cold load),
// or call `__tunn.debug()` in the console. Silent otherwise. It uses
// `console.debug`: enable the Verbose level in DevTools to see it.
export function dbg(topic: string, ...args: unknown[]): void {
  try {
    if (localStorage.getItem("tunn.debug") === "1") console.debug(`tunn:${topic}`, ...args);
  } catch {
    // private mode, no storage: stay quiet
  }
}

/** Reads `?debug=1` / `?debug=0` once at load and remembers it. */
export function initDebug(): void {
  try {
    const v = new URLSearchParams(location.search).get("debug");
    if (v === "1" || v === "true" || v === "") localStorage.setItem("tunn.debug", "1");
    else if (v === "0" || v === "false") localStorage.setItem("tunn.debug", "0");
    if (localStorage.getItem("tunn.debug") === "1") dbg("debug", "on");
  } catch {
    // ignore
  }
}
