// The on-screen key bar's keys (touch screens). A key is a DOM-style key name
// plus fixed modifiers; the terminal widget encodes it the way a physical
// keydown would be (cursor-key mode, kitty/modifyOtherKeys), so the remote
// program can't tell the difference.

export interface Mods {
  ctrl: boolean;
  alt: boolean;
  shift: boolean;
}
export const NO_MODS: Mods = { ctrl: false, alt: false, shift: false };
export const anyMod = (m: Mods) => m.ctrl || m.alt || m.shift;

/** A modifier key cycles off → once (the next key) → locked → off. */
export type Latch = "off" | "once" | "locked";
export interface Latches {
  ctrl: Latch;
  alt: Latch;
  shift: Latch;
}
export const NO_LATCHES: Latches = { ctrl: "off", alt: "off", shift: "off" };
export const nextLatch = (l: Latch): Latch => (l === "off" ? "once" : l === "once" ? "locked" : "off");
export const latchedMods = (l: Latches): Mods => ({
  ctrl: l.ctrl !== "off",
  alt: l.alt !== "off",
  shift: l.shift !== "off",
});
/** After a key: one-shot modifiers drop, locked ones stay. */
export const releaseOnce = (l: Latches): Latches => ({
  ctrl: l.ctrl === "locked" ? "locked" : "off",
  alt: l.alt === "locked" ? "locked" : "off",
  shift: l.shift === "locked" ? "locked" : "off",
});

export interface Key {
  id: string;
  /** DOM key name: "Escape", "ArrowUp", "c", "|", "F1"… */
  key: string;
  label: string;
  /** Spoken name, when the label is a symbol. */
  title?: string;
  /** Modifiers this key always carries (^C is c + ctrl). */
  mods?: Partial<Mods>;
  /** Held down, it repeats like a physical key. */
  repeat?: boolean;
}

const k = (key: string, label: string, title?: string, extra: Partial<Key> = {}): Key => ({
  id: extra.mods ? `${Object.keys(extra.mods).join("+")}+${key}` : key,
  key,
  label,
  title,
  ...extra,
});
const ctrl = (c: string) => k(c, `^${c.toUpperCase()}`, `Ctrl+${c.toUpperCase()}`, { mods: { ctrl: true } });

export const ARROWS: Key[] = [
  k("ArrowLeft", "←", "Left", { repeat: true }),
  k("ArrowDown", "↓", "Down", { repeat: true }),
  k("ArrowUp", "↑", "Up", { repeat: true }),
  k("ArrowRight", "→", "Right", { repeat: true }),
];

/** The always-visible row: what a phone keyboard lacks, most used first. */
export const PRIMARY: Key[] = [k("Escape", "Esc"), k("Tab", "Tab"), ctrl("c")];

/** The extra row behind "more": symbols awkward on phone keyboards, navigation, muxer prefixes. */
export const SECONDARY: Key[] = [
  k("Tab", "⇧Tab", "Shift+Tab", { mods: { shift: true } }),
  k("|", "|", "Pipe"),
  k("~", "~", "Tilde"),
  k("/", "/", "Slash"),
  k("-", "-", "Minus"),
  k("_", "_", "Underscore"),
  k("Backspace", "⌫", "Backspace", { repeat: true }),
  k("Home", "Home", undefined, { repeat: true }),
  k("End", "End", undefined, { repeat: true }),
  k("PageUp", "PgUp", "Page up", { repeat: true }),
  k("PageDown", "PgDn", "Page down", { repeat: true }),
  ctrl("b"),
  ctrl("d"),
  ctrl("z"),
  ctrl("l"),
  ctrl("r"),
  ...Array.from({ length: 12 }, (_, i) => k(`F${i + 1}`, `F${i + 1}`)),
];

export const ENTER: Key = k("Enter", "⏎", "Enter");
