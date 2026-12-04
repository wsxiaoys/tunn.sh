// The terminal widget behind one small interface: wterm's DOM
// renderer with libghostty's VT core (@wterm/ghostty). If the Ghostty WASM
// can't load, wterm's built-in core is used. Swapping in ghostty-web or
// xterm.js later only touches this file.
import { WTerm } from "@wterm/dom";
import { GhosttyCore } from "@wterm/ghostty";
import "@wterm/dom/css";
import type { Size } from "../proto/webproto";
import { cssPalette, legibleCells } from "./contrast";
import { anyMod, type Mods } from "./keys";

export interface Terminal {
  write(b: Uint8Array): void;
  focus(): void;
  blur(): void;
  /** Whether the terminal holds the keyboard focus. */
  focused(): boolean;
  size(): Size;
  /** A key as if pressed on a physical keyboard, with modifiers. */
  key(key: string, mods: Mods): void;
  /** Text as typed (an input line): newlines become Enter; multi-line text goes as one paste. */
  type(text: string): void;
  /** Text as a clipboard paste (bracketed when the program asked for it). */
  paste(text: string): void;
  setFontSize(px: number): void;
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
  /** Sticky modifiers, applied to the next key typed. */
  mods?: () => Mods;
  /** A typed key consumed the sticky modifiers. */
  onModsUsed?: () => void;
  fontSize?: number;
}

// wterm's input handler isn't public API, but it is what a physical keydown
// goes through; using it keeps cursor-key mode, kitty and modifyOtherKeys right.
interface WTermInput {
  encodeKey(k: { key: string; ctrlKey: boolean; altKey: boolean; shiftKey: boolean; metaKey: boolean }): string | null;
  sendPaste(text: string): void;
}
interface WTermPrivate {
  input: WTermInput | null;
  _deliverInput?: (data: string) => void;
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

export const FONT_MIN = 9;
export const FONT_MAX = 24;
export const clampFont = (px: number) => Math.round(Math.min(FONT_MAX, Math.max(FONT_MIN, px)));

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
  if (o.fontSize) el.style.setProperty("--term-font-size", `${clampFont(o.fontSize)}px`);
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
  const deliver = (s: string) => (priv._deliverInput ? priv._deliverInput.call(term, s) : o.onData(enc.encode(s)));
  const textarea = () => el.querySelector("textarea");


  function encode(key: string, m: Mods): string | null {
    // Shift on a letter is its capital; the encoder only shifts named keys.
    if (m.shift && !m.ctrl && [...key].length === 1) key = key.toUpperCase();
    return (
      priv.input?.encodeKey({ key, ctrlKey: m.ctrl, altKey: m.alt, shiftKey: m.shift, metaKey: false }) ?? null
    );
  }

  // Sticky modifiers meet the next typed key. Capture phase, before wterm's
  // own textarea handlers. Soft keyboards often send keydown 229 with no key
  // and the character only in beforeinput, so both are covered.
  const sticky = () => {
    const m = o.mods?.();
    return m && anyMod(m) ? m : null;
  };
  const consume = (e: Event, key: string, m: Mods) => {
    const seq = encode(key, m);
    e.preventDefault();
    e.stopImmediatePropagation();
    if (seq) deliver(seq);
    o.onModsUsed?.();
  };
  const onKeyDown = (e: KeyboardEvent) => {
    const m = sticky();
    if (!m || e.isComposing || e.keyCode === 229 || e.metaKey) return;
    if (["Unidentified", "Process", "Dead", "Shift", "Control", "Alt", "Meta", "CapsLock"].includes(e.key)) return;
    consume(e, e.key, { ctrl: m.ctrl || e.ctrlKey, alt: m.alt || e.altKey, shift: m.shift || e.shiftKey });
  };
  const onBeforeInput = (e: InputEvent) => {
    const m = sticky();
    if (!m || e.isComposing || e.inputType !== "insertText" || !e.data || [...e.data].length !== 1) return;
    consume(e, e.data, m);
  };
  el.addEventListener("keydown", onKeyDown, true);
  el.addEventListener("beforeinput", onBeforeInput, true);

  function setFont(px: number) {
    el.style.setProperty("--term-font-size", `${clampFont(px)}px`);
    term.fit();
  }

  return {
    write: (b) => term.write(b),
    focus: () => term.focus(),
    blur: () => textarea()?.blur(),
    focused: () => !!textarea() && document.activeElement === textarea(),
    size: () => ({ cols: term.cols, rows: term.rows }),
    key: (key, m) => {
      const seq = encode(key, m);
      if (seq) deliver(seq);
    },
    type: (text) => {
      if (/[\r\n]/.test(text)) priv.input?.sendPaste(text);
      else if (text) deliver(text);
    },
    paste: (text) => {
      if (text) priv.input?.sendPaste(text);
    },
    setFontSize: setFont,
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
    dispose: () => {
      el.removeEventListener("keydown", onKeyDown, true);
      el.removeEventListener("beforeinput", onBeforeInput, true);
      term.destroy();
    },
  };
}
