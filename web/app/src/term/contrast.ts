// Minimum contrast for text on a colored background, like xterm.js's
// minimumContrastRatio. A program that picks a fixed background but leaves the
// text in the terminal's default color (pi's message boxes, say) can end up
// dark on dark once the page is light, or light on light once it's dark; the
// text color is moved just far enough to read again. Backgrounds are left
// alone, except a neutral one made for the other theme (flipPanel). wterm
// has no such option, so this sits between its core and its renderer.

export type Rgb = [number, number, number];

export const MIN_CONTRAST = 4.5; // WCAG AA for body text

/** An `rgb()`/`rgba()` computed color; null when transparent or unreadable. */
export function parseRgb(css: string): Rgb | null {
  const m = css.match(/^rgba?\(\s*([\d.]+)[,\s]+([\d.]+)[,\s]+([\d.]+)(?:\s*[,/]\s*([\d.]+%?))?\s*\)$/);
  if (!m) return null;
  if (m[4] !== undefined) {
    const a = m[4].endsWith("%") ? Number(m[4].slice(0, -1)) / 100 : Number(m[4]);
    if (a < 1) return null; // translucent: what's behind it decides, leave it
  }
  return [Number(m[1]), Number(m[2]), Number(m[3])];
}

function channel(c: number): number {
  const s = c / 255;
  return s <= 0.03928 ? s / 12.92 : ((s + 0.055) / 1.055) ** 2.4;
}

/** WCAG relative luminance. */
export function luminance([r, g, b]: Rgb): number {
  return 0.2126 * channel(r) + 0.7152 * channel(g) + 0.0722 * channel(b);
}

/** WCAG contrast ratio, 1 to 21. */
export function contrast(a: Rgb, b: Rgb): number {
  const la = luminance(a);
  const lb = luminance(b);
  return (Math.max(la, lb) + 0.05) / (Math.min(la, lb) + 0.05);
}

/** `fg` moved toward black or white, in steps, until it reads on `bg`. */
function push(fg: Rgb, bg: Rgb, ratio: number, lighter: boolean): Rgb {
  let c: Rgb = [...fg];
  for (let i = 0; i < 20 && contrast(c, bg) < ratio; i++) {
    c = lighter
      ? (c.map((v) => Math.min(255, Math.round(v + (255 - v) * 0.15 + 1))) as Rgb)
      : (c.map((v) => Math.max(0, Math.round(v * 0.85 - 1))) as Rgb);
  }
  return c;
}

/**
 * The text color to paint `fg` on `bg` with: null when it already reads.
 * It moves away from the background (lighter on a dark one); if that can't
 * reach the ratio, whichever direction does better wins.
 */
export function readable(fg: Rgb, bg: Rgb, ratio = MIN_CONTRAST): Rgb | null {
  if (contrast(fg, bg) >= ratio) return null;
  // Below this luminance, white contrasts more than black does.
  const darkBg = luminance(bg) < 0.179;
  const first = push(fg, bg, ratio, darkBg);
  if (contrast(first, bg) >= ratio) return first;
  const other = push(fg, bg, ratio, !darkBg);
  return contrast(other, bg) > contrast(first, bg) ? other : first;
}

export const css = ([r, g, b]: Rgb) => `rgb(${r}, ${g}, ${b})`;

/** The colors cells resolve against: the theme's defaults and 16 ANSI colors. */
export interface Palette {
  fg: Rgb;
  bg: Rgb;
  ansi: Rgb[];
}

const DEFAULT = 256;
const REVERSE = 0x20;

/** Box-drawing characters: U+2500–U+257F (│ ─ ┌ ┐ ├ …). */
const isLine = (c: { char?: number }) => c.char !== undefined && c.char >= 0x2500 && c.char <= 0x257f;

const unpack = (v: number): Rgb => [(v >> 16) & 0xff, (v >> 8) & 0xff, v & 0xff];
const pack = ([r, g, b]: Rgb) => (r << 16) | (g << 8) | b;

/** xterm's 256-color palette beyond the 16 themed ones. */
function xterm256(i: number): Rgb {
  if (i < 232) {
    const n = i - 16;
    return [Math.floor(n / 36) * 51, (Math.floor(n / 6) % 6) * 51, (n % 6) * 51];
  }
  const l = (i - 232) * 10 + 8;
  return [l, l, l];
}

function resolve(index: number, rgb: number | undefined, p: Palette, fallback: Rgb): Rgb {
  if (rgb !== undefined) return unpack(rgb);
  if (index === DEFAULT || index > 255) return fallback;
  return index < 16 ? (p.ansi[index] ?? fallback) : xterm256(index);
}

interface Cell {
  char?: number;
  fg: number;
  bg: number;
  flags: number;
  fgRgb?: number;
  bgRgb?: number;
}
interface CellSource {
  getCell(row: number, col: number): Cell;
  getScrollbackCell?(offset: number, col: number): Cell;
}

/**
 * Wraps a terminal core's cell reads so a cell with its own background gets a
 * readable text color: the renderer then paints it as if the program had
 * picked it. Cells on the default background are left alone (the theme
 * already reads), and so are backgrounds. `palette()` is read again after
 * `refresh()`, on a theme change.
 */
export function legibleCells(core: CellSource, palette: () => Palette | null, ratio = MIN_CONTRAST): { refresh(): void } {
  let p = palette();
  let cache = new Map<string, [number | null, number | null]>();
  const fix = <C extends Cell>(c: C): C => {
    if (!p) return c;
    const reverse = !!(c.flags & REVERSE);
    const ownBg = c.bg !== DEFAULT || c.bgRgb !== undefined;
    if (!ownBg && !reverse) return isLine(c) ? line(c) : c;
    let fg = resolve(c.fg, c.fgRgb, p, p.fg);
    let bg = resolve(c.bg, c.bgRgb, p, p.bg);
    if (reverse) [fg, bg] = [bg, fg];
    const key = `${pack(fg)},${pack(bg)},${reverse && !ownBg ? 1 : 0}`;
    let out = cache.get(key);
    if (out === undefined) {
      // A program's own neutral background, picked for the other theme,
      // flips to this one. Not under reverse video: that's a highlight.
      const nbg = reverse ? null : flipPanel(bg, p.bg);
      const nfg = readable(fg, nbg ?? bg, ratio);
      out = [nfg ? pack(nfg) : null, nbg ? pack(nbg) : null];
      cache.set(key, out);
    }
    const [nfg, nbg] = out;
    if (nfg === null && nbg === null) return c;
    // Under reverse video the background slot carries the text color.
    if (reverse) return nfg === null ? c : { ...c, bgRgb: nfg };
    return { ...c, ...(nfg !== null && { fgRgb: nfg }), ...(nbg !== null && { bgRgb: nbg }) };
  };
  // A box-drawing line on the page's own background, in a program's fixed
  // gray made for the other theme (herdr's dividers): its lightness flips to
  // this theme, so it reads as a quiet divider rather than a heavy bar. Lines
  // in a themed or colored ink stay as they are.
  const lines = new Map<number, number | null>();
  const line = <C extends Cell>(c: C): C => {
    const ink = c.fgRgb !== undefined ? unpack(c.fgRgb) : c.fg >= 16 && c.fg <= 255 ? xterm256(c.fg) : null;
    if (!ink) return c;
    const k = pack(ink);
    let out = lines.get(k);
    if (out === undefined) {
      const f = flipPanel(ink, p!.bg);
      out = f ? pack(f) : null;
      lines.set(k, out);
    }
    return out === null ? c : { ...c, fgRgb: out };
  };
  const getCell = core.getCell.bind(core);
  core.getCell = (row, col) => fix(getCell(row, col));
  if (core.getScrollbackCell) {
    const sb = core.getScrollbackCell.bind(core);
    core.getScrollbackCell = (offset, col) => fix(sb(offset, col));
  }
  return {
    refresh() {
      p = palette();
      cache = new Map();
      lines.clear();
    },
  };
}

// OKLab (Björn Ottosson): lightness on its own axis, so a color's lightness can
// flip while its hue and chroma stay.
type Lab = [number, number, number];
const lin = (c: number) => channel(c);
const unlin = (v: number) => {
  const c = v <= 0.0031308 ? 12.92 * v : 1.055 * v ** (1 / 2.4) - 0.055;
  return Math.max(0, Math.min(255, Math.round(c * 255)));
};
export function toLab([r, g, b]: Rgb): Lab {
  const [R, G, B] = [lin(r), lin(g), lin(b)];
  const l = Math.cbrt(0.4122214708 * R + 0.5363015887 * G + 0.0514459929 * B);
  const m = Math.cbrt(0.2119034982 * R + 0.6806995451 * G + 0.1073969566 * B);
  const s = Math.cbrt(0.0883024619 * R + 0.2817188376 * G + 0.6299787005 * B);
  return [
    0.2104542553 * l + 0.793617785 * m - 0.0040720468 * s,
    1.9779984951 * l - 2.428592205 * m + 0.4505937099 * s,
    0.0259040371 * l + 0.7827717662 * m - 0.808675766 * s,
  ];
}
export function fromLab([L, a, b]: Lab): Rgb {
  const l = (L + 0.3963377774 * a + 0.2158037573 * b) ** 3;
  const m = (L - 0.1055613458 * a - 0.0638541728 * b) ** 3;
  const s = (L - 0.0894841775 * a - 1.291485548 * b) ** 3;
  return [
    unlin(4.0767416621 * l - 3.3077115913 * m + 0.2309699292 * s),
    unlin(-1.2684380046 * l + 2.6097574011 * m - 0.3413193965 * s),
    unlin(-0.0041960863 * l - 0.7034186147 * m + 1.707608649 * s),
  ];
}

/** Where a dark terminal and a light one sit, in OKLab lightness. */
const DARK_L = 0.2;
const LIGHT_L = 0.97;
/** Below this chroma a color reads as a gray (a panel), not as a color. */
const NEUTRAL = 0.06;

/**
 * A program's own background, flipped to this theme when it was clearly made
 * for the other one: a near-gray (a panel, a message box, a bar) on the far
 * side of the page's lightness. Its lightness is mirrored, so a box slightly
 * lighter than a dark terminal becomes one slightly darker than a light
 * terminal; hue and chroma stay. Colored backgrounds (a selected tab, a diff
 * line) and ones already on this side are left as they are. Null: unchanged.
 */
export function flipPanel(bg: Rgb, page: Rgb): Rgb | null {
  const [L, a, b] = toLab(bg);
  if (Math.hypot(a, b) > NEUTRAL) return null;
  const pageL = toLab(page)[0];
  const light = pageL > 0.6;
  if (light ? L >= 0.5 : L <= 0.6) return null;
  const other = light ? DARK_L : LIGHT_L;
  const flipped = Math.max(0, Math.min(1, pageL + other - L));
  return fromLab([flipped, a, b]);
}

/** The palette a wterm element's CSS resolves to. */
export function cssPalette(el: HTMLElement): Palette | null {
  const probe = document.createElement("span");
  probe.style.display = "none";
  el.appendChild(probe);
  try {
    const read = (v: string) => {
      probe.style.color = `var(${v})`;
      return parseRgb(getComputedStyle(probe).color);
    };
    const fg = read("--term-fg");
    const bg = read("--term-bg");
    if (!fg || !bg) return null;
    const ansi: Rgb[] = [];
    for (let i = 0; i < 16; i++) ansi.push(read(`--term-color-${i}`) ?? fg);
    return { fg, bg, ansi };
  } finally {
    probe.remove();
  }
}
