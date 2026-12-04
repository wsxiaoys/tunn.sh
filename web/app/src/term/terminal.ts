// The terminal widget behind one small interface: wterm's DOM
// renderer with libghostty's VT core (@wterm/ghostty). If the Ghostty WASM
// can't load, wterm's built-in core is used. Swapping in ghostty-web or
// xterm.js later only touches this file.
import { WTerm } from "@wterm/dom";
import { GhosttyCore } from "@wterm/ghostty";
import "@wterm/dom/css";
import type { Size } from "../proto/webproto";
import { cssPalette, legibleCells } from "./contrast";

export interface Terminal {
  write(b: Uint8Array): void;
  focus(): void;
  size(): Size;
  /** Text as a clipboard paste (bracketed when the program asked for it). */
  paste(text: string): void;
  /** The page's light/dark changed: repaint with the new colors. Programs
   *  aren't told (no mode 2031 report); ones that ask get the new colors. */
  themeChanged(): void;
  dispose(): void;
}

export interface TerminalOptions {
  onData: (b: Uint8Array) => void;
  onResize: (s: Size) => void;
  onTitle?: (t: string) => void;
  /** The folder the shell reported (OSC 7), live; "" when it clears. */
  onCwd?: (path: string) => void;
}

// wterm's input handler isn't public API, used here for bracketed paste.
interface WTermInput {
  sendPaste(text: string): void;
}
interface WTermPrivate {
  input: WTermInput | null;
  _cssThemeKey?: string | null;
  _syncCssThemeColors?: (o: { quiet: boolean }) => void;
  _scheduleRender?: () => void;
  renderer?: { invalidateColors?: () => void } | null;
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

/** A shell-reported OSC 7 URI as a path; "" when empty or not a file URI. */
function cwdOf(uri: string): string {
  if (!uri) return "";
  try {
    const u = new URL(uri);
    if (u.protocol !== "file:") return "";
    return decodeURIComponent(u.pathname);
  } catch {
    return "";
  }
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
    onWorkingDirectory: (uri) => o.onCwd?.(cwdOf(uri)),
    // OSC 52 from the remote: copy only while this page is focused.
    onClipboardWrite: (text) => {
      if (document.hasFocus()) void navigator.clipboard?.writeText(text).catch(() => {});
    },
  });
  await term.init();
  const priv = term as unknown as WTermPrivate;
  // Text on a program's own background stays readable whatever the theme.
  const legible = term.bridge ? legibleCells(term.bridge, () => cssPalette(el)) : null;

  return {
    write: (b) => term.write(b),
    focus: () => term.focus(),
    size: () => ({ cols: term.cols, rows: term.rows }),
    paste: (text) => {
      if (text) priv.input?.sendPaste(text);
    },
    themeChanged: () => {
      // Quietly: wterm's own path (setThemeColors) also sends programs a
      // light/dark report, and under a multiplexer shared by several windows
      // that flips every window's theme. Programs that ask still get the
      // current colors.
      legible?.refresh();
      priv._cssThemeKey = null;
      priv._syncCssThemeColors?.call(term, { quiet: true });
      priv.renderer?.invalidateColors?.();
      priv._scheduleRender?.call(term);
    },
    dispose: () => term.destroy(),
  };
}
