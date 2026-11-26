// The terminal widget behind one small interface (PLAN-M4 §6): wterm's DOM
// renderer with libghostty's VT core (@wterm/ghostty). If the Ghostty WASM
// can't load, wterm's built-in core is used. Swapping in ghostty-web or
// xterm.js later only touches this file.
import { WTerm } from "@wterm/dom";
import { GhosttyCore } from "@wterm/ghostty";
import "@wterm/dom/css";
import type { Size } from "../proto/webproto";
import { anyMod, type Mods } from "./keys";

export interface Terminal {
  write(b: Uint8Array): void;
  focus(): void;
  blur(): void;
  /** Whether the terminal holds the keyboard focus (on a phone: the soft keyboard is up for it). */
  focused(): boolean;
  size(): Size;
  /** A key as if pressed on a physical keyboard, with modifiers. */
  key(key: string, mods: Mods): void;
  /** Text as typed (an input line): newlines become Enter; multi-line text goes as one paste. */
  type(text: string): void;
  /** Text as a clipboard paste (bracketed when the program asked for it). */
  paste(text: string): void;
  setFontSize(px: number): void;
  /** The page's light/dark changed: re-read the colors from CSS and tell the
   *  program (mode 2031), so a TUI that follows the terminal can switch too. */
  themeChanged(): void;
  dispose(): void;
}

export interface TerminalOptions {
  onData: (b: Uint8Array) => void;
  onResize: (s: Size) => void;
  onTitle?: (t: string) => void;
  /** The folder the shell reported (OSC 7), live; "" when it clears. */
  onCwd?: (path: string) => void;
  /** Sticky modifiers from the key bar, applied to the next key typed on any keyboard. */
  mods?: () => Mods;
  /** A typed key consumed the sticky modifiers. */
  onModsUsed?: () => void;
  /** Two-finger pinch on the terminal: the new font size. */
  onPinch?: (px: number) => void;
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
  _rowHeight?: number;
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

/** A CSS color as an X11 rgb: spec, the form OSC 10/11 replies use. */
function x11(el: HTMLElement, cssVar: string): string | null {
  const probe = document.createElement("span");
  probe.style.display = "none";
  probe.style.color = `var(${cssVar})`;
  el.appendChild(probe);
  const m = getComputedStyle(probe).color.match(/rgba?\(\s*([\d.]+)[,\s]+([\d.]+)[,\s]+([\d.]+)/);
  probe.remove();
  if (!m) return null;
  const h = (v: string) => Math.round(Number(v)).toString(16).padStart(2, "0").repeat(2);
  return `rgb:${h(m[1])}/${h(m[2])}/${h(m[3])}`;
}

export async function createTerminal(el: HTMLElement, o: TerminalOptions): Promise<Terminal> {
  const core = await ghostty();
  if (o.fontSize) el.style.setProperty("--term-font-size", `${clampFont(o.fontSize)}px`);
  // A light/dark flip is announced with a mode 2031 report. A multiplexer
  // (herdr) passes that on to its panes and only then asks us for the new
  // colors, so a pane that asks at once (pi) is told the old ones and picks
  // the wrong theme. The new colors go out just ahead of the report instead,
  // as the replies the multiplexer is about to ask for.
  let flipping = false;
  let flipTimer = 0;
  function withColors(s: string): string {
    if (!/\x1b\[\?997;[12]n/.test(s)) return s;
    flipping = false;
    const fg = x11(el, "--term-fg");
    const bg = x11(el, "--term-bg");
    if (!fg || !bg) return s;
    return `\x1b]10;${fg}\x1b\\\x1b]11;${bg}\x1b\\` + s;
  }

  const term = new WTerm(el, {
    ...(core ? { core } : {}),
    autoResize: true,
    cursorBlink: true,
    onData: (s) => o.onData(enc.encode(flipping ? withColors(s) : s)),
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

  // Touch: one finger scrolls. When the program tracks the mouse (tmux, herdr,
  // vim…) the swipe becomes wheel reports, like a trackpad would send. Two
  // fingers pinch the font size.
  let lastY = 0;
  let acc = 0;
  let pinch: { d: number; px: number } | null = null;
  const dist = (t: TouchList) => Math.hypot(t[0].clientX - t[1].clientX, t[0].clientY - t[1].clientY);
  const fontPx = () => parseFloat(getComputedStyle(el).getPropertyValue("--term-font-size")) || 14;
  const onTouchStart = (e: TouchEvent) => {
    if (e.touches.length === 2) {
      pinch = { d: dist(e.touches), px: fontPx() };
    } else if (e.touches.length === 1) {
      lastY = e.touches[0].clientY;
      acc = 0;
    }
  };
  const onTouchMove = (e: TouchEvent) => {
    if (e.touches.length === 2 && pinch) {
      e.preventDefault();
      const px = clampFont(pinch.px * (dist(e.touches) / pinch.d));
      if (px !== fontPx()) {
        setFont(px);
        o.onPinch?.(px);
      }
      return;
    }
    if (e.touches.length !== 1 || pinch) return;
    const tracking = term.bridge?.mouseTracking?.() ?? 0;
    const atBottom = el.scrollHeight - el.clientHeight - el.scrollTop < 4;
    const t = e.touches[0];
    const dy = t.clientY - lastY;
    lastY = t.clientY;
    if (!tracking || !atBottom) return;
    e.preventDefault();
    acc += dy;
    const step = priv._rowHeight || 17;
    while (Math.abs(acc) >= step) {
      const up = acc > 0; // finger down: content scrolls up, like a wheel turned up
      acc += up ? -step : step;
      el.dispatchEvent(
        new WheelEvent("wheel", { deltaY: up ? -step : step, clientX: t.clientX, clientY: t.clientY, bubbles: true, cancelable: true }),
      );
    }
  };
  const onTouchEnd = (e: TouchEvent) => {
    if (e.touches.length === 0) pinch = null;
  };
  // iOS Safari zooms the page on pinch regardless of touchmove: stop its gesture events too.
  const noGesture = (e: Event) => e.preventDefault();
  el.addEventListener("touchstart", onTouchStart, { passive: true });
  el.addEventListener("touchmove", onTouchMove, { passive: false });
  el.addEventListener("touchend", onTouchEnd, { passive: true });
  el.addEventListener("touchcancel", onTouchEnd, { passive: true });
  el.addEventListener("gesturestart", noGesture);

  // A tap on a program that tracks the mouse (herdr's switch button, tmux,
  // vim) is a click for it, not a request to type. wterm focuses its input
  // on every press and click, which on a phone throws the keyboard over the
  // screen: for such a tap the input asks for no keyboard (inputmode=none)
  // and gives the focus back once wterm has sent the click. A tap on a plain
  // shell still raises the keyboard, and one while typing keeps it up.
  let quietTap = false;
  const onPointerDown = (e: PointerEvent) => {
    const ta = textarea();
    quietTap =
      e.pointerType === "touch" &&
      !!ta &&
      document.activeElement !== ta &&
      !!(term.bridge?.mouseTracking?.() ?? 0) &&
      !(e.target as Element | null)?.closest?.(".term-link");
    if (quietTap) ta!.setAttribute("inputmode", "none");
  };
  const onClick = (e: MouseEvent) => {
    if (!quietTap) return;
    quietTap = false;
    e.preventDefault(); // wterm skips its click focus on a handled click
    const ta = textarea();
    setTimeout(() => {
      if (ta && document.activeElement === ta) ta.blur();
      ta?.removeAttribute("inputmode");
    });
  };
  el.addEventListener("pointerdown", onPointerDown, true);
  el.addEventListener("click", onClick, true);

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
      flipping = true; // only this flip's report carries the colors, not a reply to a query
      window.clearTimeout(flipTimer);
      flipTimer = window.setTimeout(() => (flipping = false), 1000);
      term.setThemeColors(null);
    },
    dispose: () => {
      el.removeEventListener("keydown", onKeyDown, true);
      el.removeEventListener("beforeinput", onBeforeInput, true);
      el.removeEventListener("touchstart", onTouchStart);
      el.removeEventListener("touchmove", onTouchMove);
      el.removeEventListener("touchend", onTouchEnd);
      el.removeEventListener("touchcancel", onTouchEnd);
      el.removeEventListener("gesturestart", noGesture);
      el.removeEventListener("pointerdown", onPointerDown, true);
      el.removeEventListener("click", onClick, true);
      term.destroy();
    },
  };
}
