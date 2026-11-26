// Light/dark: a stored choice overrides the system's, and the system's changes
// still apply while no choice is set. The resolved theme lives on
// <html data-theme>, which the stylesheet keys its two palettes off. The
// inline script in index.html applies it before first paint; initTheme keeps
// it honest afterwards.
import { useEffect, useState } from "preact/hooks";

export type Theme = "light" | "dark";
export type ThemePref = Theme | "system";

const KEY = "tunn.theme";
const lightQuery = window.matchMedia("(prefers-color-scheme: light)");
const THEME_COLOR: Record<Theme, string> = { light: "#f6f6f4", dark: "#161616" };
const listeners = new Set<() => void>();

/** The stored choice, or "system" when none was made. */
export function themePref(): ThemePref {
  try {
    const v = localStorage.getItem(KEY);
    return v === "light" || v === "dark" ? v : "system";
  } catch {
    return "system";
  }
}

/** The choice as concrete light/dark, resolving "system" against the OS. */
export function resolvedTheme(pref: ThemePref = themePref()): Theme {
  return pref === "system" ? (lightQuery.matches ? "light" : "dark") : pref;
}

function apply(): void {
  const theme = resolvedTheme();
  document.documentElement.dataset.theme = theme;
  const meta = document.querySelector<HTMLMetaElement>("meta#tc");
  if (meta) meta.content = THEME_COLOR[theme];
  for (const l of listeners) l();
}

/** Stores a choice and paints it. */
export function setThemePref(pref: ThemePref): void {
  try {
    localStorage.setItem(KEY, pref);
  } catch {
    /* private mode: the theme still applies for this page */
  }
  apply();
}

/** Flips light/dark, making the choice explicit (no longer "system"). */
export function toggleTheme(): Theme {
  const next: Theme = resolvedTheme() === "dark" ? "light" : "dark";
  setThemePref(next);
  return next;
}

/** Apply the theme and follow the OS while the choice is "system". */
export function initTheme(): void {
  apply();
  lightQuery.addEventListener("change", () => {
    if (themePref() === "system") apply();
  });
}

/** The current preference and resolved theme, live. */
export function useTheme(): { pref: ThemePref; theme: Theme } {
  const [v, setV] = useState<{ pref: ThemePref; theme: Theme }>(() => ({
    pref: themePref(),
    theme: resolvedTheme(),
  }));
  useEffect(() => {
    const l = () => setV({ pref: themePref(), theme: resolvedTheme() });
    listeners.add(l);
    return () => {
      listeners.delete(l);
    };
  }, []);
  return v;
}
