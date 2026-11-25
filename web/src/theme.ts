// Light / dark: the page and the terminal follow the OS by default, with an
// explicit override kept in localStorage (PLAN-M4 §5). `data-theme` on <html>
// is the single switch CSS keys off; index.html sets it before first paint so
// there is no flash, and initTheme() keeps the "system" choice in step with the
// OS afterwards.

export type Theme = "system" | "light" | "dark";
export type Resolved = "light" | "dark";

const KEY = "tunn.theme";
const ORDER: Theme[] = ["system", "light", "dark"];

export const THEME_LABEL: Record<Theme, string> = {
  system: "◐ auto",
  light: "☀ light",
  dark: "☾ dark",
};

const META: Record<Resolved, string> = { light: "#f6f6f4", dark: "#161616" };

function stored(): Theme {
  try {
    const v = localStorage.getItem(KEY);
    return v === "light" || v === "dark" ? v : "system";
  } catch {
    return "system";
  }
}

function prefersLight(): boolean {
  return window.matchMedia?.("(prefers-color-scheme: light)").matches ?? false;
}

function resolve(t: Theme): Resolved {
  return t === "system" ? (prefersLight() ? "light" : "dark") : t;
}

/** Paints a choice: sets `data-theme` and keeps the PWA status bar in step. */
function paint(t: Theme): void {
  const r = resolve(t);
  document.documentElement.dataset.theme = r;
  document.querySelector('meta[name="theme-color"]')?.setAttribute("content", META[r]);
}

export function getTheme(): Theme {
  return stored();
}

export function setTheme(t: Theme): void {
  try {
    localStorage.setItem(KEY, t);
  } catch {
    // private mode: the choice just won't persist
  }
  paint(t);
}

/** system → light → dark → system */
export function cycleTheme(): Theme {
  const next = ORDER[(ORDER.indexOf(getTheme()) + 1) % ORDER.length];
  setTheme(next);
  return next;
}

/** Applies the saved choice and follows the OS while it is "system". */
export function initTheme(): () => void {
  paint(stored());
  const mq = window.matchMedia?.("(prefers-color-scheme: light)");
  const onChange = () => {
    if (getTheme() === "system") paint("system");
  };
  mq?.addEventListener("change", onChange);
  return () => mq?.removeEventListener("change", onChange);
}
