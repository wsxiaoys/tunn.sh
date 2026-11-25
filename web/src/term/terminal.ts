// The terminal widget behind one small interface (PLAN-M4 §6): wterm's DOM
// renderer with libghostty's VT core (@wterm/ghostty). If the Ghostty WASM
// can't load, wterm's built-in core is used. Swapping in ghostty-web or
// xterm.js later only touches this file.
import { WTerm } from "@wterm/dom";
import { GhosttyCore } from "@wterm/ghostty";
import "@wterm/dom/css";
import type { Size } from "../proto/webproto";

export interface Terminal {
  write(b: Uint8Array): void;
  focus(): void;
  size(): Size;
  dispose(): void;
}

export interface TerminalOptions {
  onData: (b: Uint8Array) => void;
  onResize: (s: Size) => void;
  onTitle?: (t: string) => void;
}

const enc = new TextEncoder();
let corePromise: Promise<GhosttyCore | null> | null = null;

function ghostty(): Promise<GhosttyCore | null> {
  corePromise ??= GhosttyCore.load().catch((e) => {
    console.warn("tunn: libghostty failed to load, using wterm's core", e);
    return null;
  });
  return corePromise;
}

export async function createTerminal(el: HTMLElement, o: TerminalOptions): Promise<Terminal> {
  const core = await ghostty();
  const term = new WTerm(el, {
    ...(core ? { core } : {}),
    autoResize: true,
    cursorBlink: true,
    onData: (s) => o.onData(enc.encode(s)),
    onBinary: (b) => o.onData(b),
    onResize: (cols, rows) => o.onResize({ cols, rows }),
    onTitle: o.onTitle,
    // OSC 52 from the remote: copy only while this page is focused.
    onClipboardWrite: (text) => {
      if (document.hasFocus()) void navigator.clipboard?.writeText(text).catch(() => {});
    },
  });
  await term.init();
  return {
    write: (b) => term.write(b),
    focus: () => term.focus(),
    size: () => ({ cols: term.cols, rows: term.rows }),
    dispose: () => term.destroy(),
  };
}
