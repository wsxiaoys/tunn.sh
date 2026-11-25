import { useEffect, useRef, useState } from "preact/hooks";
import type { Msg } from "../proto/webproto";
import { navigate, nodePath, onLinkClick } from "../router";
import { muxer, shellLabel } from "../shell";
import { cycleTheme, getTheme, THEME_LABEL } from "../theme";

const isSafari = /Safari\//.test(navigator.userAgent) && !/Chrome\/|Chromium\/|Edg\//.test(navigator.userAgent);
const standalone =
  window.matchMedia?.("(display-mode: standalone)").matches || (navigator as { standalone?: boolean }).standalone;

/** The home page: the room's nodes, one click (or enter) to a shell. */
export function Home({ room, live }: { room: Msg; live: boolean }) {
  const nodes = room.nodes ?? [];
  const [sel, setSel] = useState(() => Math.max(0, nodes.findIndex((n) => n.online)));
  const [theme, setTheme] = useState(getTheme);
  const list = useRef<HTMLUListElement>(null);

  useEffect(() => {
    document.title = `tunn.sh · ${room.room}`;
  }, [room.room]);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.metaKey || e.ctrlKey || e.altKey) return;
      if (e.key === "t") {
        setTheme(cycleTheme());
        e.preventDefault();
        return;
      }
      if (nodes.length === 0) return;
      let i = sel;
      if (e.key === "ArrowDown" || e.key === "j") i = Math.min(sel + 1, nodes.length - 1);
      else if (e.key === "ArrowUp" || e.key === "k") i = Math.max(sel - 1, 0);
      else if (e.key === "Enter" && nodes[sel]) {
        if (document.activeElement?.tagName === "A") return; // the focused link handles it
        navigate(nodePath(nodes[sel].name));
        return;
      } else return;
      e.preventDefault();
      setSel(i);
      list.current?.querySelectorAll("a")[i]?.focus();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  });

  return (
    <main class="home">
      <header>
        <span class="brand">tunn.sh</span>
        <span class="muted">{` · ${room.room}`}</span>
        <span class="spacer" />
        {!live && <span class="warn small">reconnecting…</span>}
        <button
          type="button"
          class="themebtn"
          title={`theme: ${theme} · press t`}
          aria-label={`Theme: ${theme}`}
          onClick={() => setTheme(cycleTheme())}
        >
          {THEME_LABEL[theme]}
        </button>
      </header>
      {isSafari && !standalone && (
        <div class="notice">
          Safari deletes this browser's key after 7 days without a visit. Add this page to the Dock / Home Screen
          (Share → Add to Home Screen) to keep it, or you'll need to pair again.
        </div>
      )}
      <ul class="nodes" ref={list}>
        {nodes.map((n, i) => {
          const mux = muxer(n);
          return (
            <li key={n.name}>
              <a
                href={nodePath(n.name)}
                class={(i === sel ? "sel" : "") + (n.online ? "" : " off")}
                onClick={(e) => onLinkClick(e, nodePath(n.name))}
                onFocus={() => setSel(i)}
                onMouseEnter={() => setSel(i)}
              >
                <span class="dot">{n.online ? "●" : "○"}</span>
                <span class="name">{n.name}</span>
                <span class="platform">{n.online ? (n.platform ?? "") : "offline"}</span>
                <span class={mux ? "shell mux" : "shell"} title={n.shell || "the user's login shell"}>
                  {n.online ? shellLabel(n) : ""}
                </span>
              </a>
            </li>
          );
        })}
      </ul>
      {nodes.length === 0 && (
        <p class="muted empty">
          No nodes yet. Connect one with <code>ssh {room.jump ?? "tunn.sh"} connect | sh</code>.
        </p>
      )}
      <footer class="muted small">
        <span>this browser: {room.me?.name}</span>
        <span>🔒 end-to-end encrypted · ↑/↓ enter · ⌘-click opens a new tab</span>
      </footer>
    </main>
  );
}
