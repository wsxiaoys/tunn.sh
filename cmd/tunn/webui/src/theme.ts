import { useCallback, useEffect, useState } from "react";

export type ThemePref = "system" | "light" | "dark";
export type ResolvedTheme = "light" | "dark";

export const THEME_STORAGE_KEY = "tunn-webui-theme";

function readStoredPref(): ThemePref {
  try {
    const raw = window.localStorage.getItem(THEME_STORAGE_KEY);
    if (raw === "light" || raw === "dark" || raw === "system") {
      return raw;
    }
  } catch {
    // Ignore storage errors.
  }
  return "system";
}

function getSystemTheme(): ResolvedTheme {
  if (
    typeof window !== "undefined" &&
    typeof window.matchMedia === "function" &&
    window.matchMedia("(prefers-color-scheme: dark)").matches
  ) {
    return "dark";
  }
  return "light";
}

export function resolveTheme(pref: ThemePref): ResolvedTheme {
  return pref === "system" ? getSystemTheme() : pref;
}

export function useTheme() {
  const [pref, setPrefState] = useState<ThemePref>(() => readStoredPref());
  const [resolved, setResolved] = useState<ResolvedTheme>(() =>
    resolveTheme(readStoredPref()),
  );

  const setThemePref = useCallback((next: ThemePref) => {
    setPrefState(next);
    try {
      window.localStorage.setItem(THEME_STORAGE_KEY, next);
    } catch {
      // Ignore storage errors.
    }
    const r = resolveTheme(next);
    setResolved(r);
    document.documentElement.dataset.theme = r;
  }, []);

  useEffect(() => {
    const r = resolveTheme(pref);
    setResolved(r);
    document.documentElement.dataset.theme = r;

    if (pref !== "system" || typeof window.matchMedia !== "function") {
      return;
    }
    const mq = window.matchMedia("(prefers-color-scheme: dark)");
    const onChange = () => {
      const next = mq.matches ? "dark" : "light";
      setResolved(next);
      document.documentElement.dataset.theme = next;
    };
    if (typeof mq.addEventListener === "function") {
      mq.addEventListener("change", onChange);
      return () => mq.removeEventListener("change", onChange);
    }
    return undefined;
  }, [pref]);

  return { pref, resolved, setThemePref };
}
