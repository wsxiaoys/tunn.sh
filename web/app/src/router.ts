import { useEffect, useState } from "preact/hooks";

// Three routes: "/" (node list), "/n/<node>" (that node's terminal) and
// "/mesh" (the room's topology).
// Real paths, so a node is a bookmark and ⌘-click opens it in a new tab;
// the browser is the tab manager (PLAN-M4 §5).

/** The room's mesh topology. */
export const MESH_PATH = "/mesh";

export function isMeshPath(path: string): boolean {
  return /^\/mesh\/?$/.test(path);
}

export function nodePath(name: string): string {
  return "/n/" + encodeURIComponent(name);
}

/** The node named by the current path, or null on the home page. */
export function nodeFromPath(path: string): string | null {
  const m = /^\/n\/([^/]+)\/?$/.exec(path);
  if (!m) return null;
  try {
    return decodeURIComponent(m[1]);
  } catch {
    return null;
  }
}

export function navigate(path: string, replace = false) {
  if (path === location.pathname) return;
  if (replace) history.replaceState(null, "", path);
  else history.pushState(null, "", path);
  window.dispatchEvent(new PopStateEvent("popstate"));
}

export function usePath(): string {
  const [path, setPath] = useState(location.pathname);
  useEffect(() => {
    const on = () => setPath(location.pathname);
    window.addEventListener("popstate", on);
    return () => window.removeEventListener("popstate", on);
  }, []);
  return path;
}

/** A link that routes in-page on a plain click and lets the browser handle ⌘/ctrl/middle clicks. */
export function onLinkClick(e: MouseEvent, path: string) {
  if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
  e.preventDefault();
  navigate(path);
}
