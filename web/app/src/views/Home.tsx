import { useEffect, useLayoutEffect, useRef, useState } from "preact/hooks";
import type { Msg } from "../proto/webproto";
import { MESH_PATH, navigate, nodePath, onLinkClick } from "../router";
import { isSafari, standalone } from "../platform";
import { muxer, shellLabel } from "../shell";
import { toggleTheme, useTheme } from "../theme";
import { Icon } from "./icons";

/** The room page header: brand, room, connection state and the theme toggle. */
export function RoomHeader({ room, live }: { room: Msg; live: boolean }) {
  const { theme } = useTheme();
  return (
    <header>
      <span class="brand">tunn.sh</span>
      <span class="muted">{`· ${room.room}`}</span>
      <span class="spacer" />
      {!live && <span class="warn small">reconnecting…</span>}
      <button
        type="button"
        class="theme-toggle"
        aria-label={theme === "dark" ? "Switch to light theme" : "Switch to dark theme"}
        title={theme === "dark" ? "Light theme" : "Dark theme"}
        onClick={() => toggleTheme()}
      >
        <Icon name={theme === "dark" ? "sun" : "moon"} />
      </button>
    </header>
  );
}

/** The home page: the room's nodes, one click (or enter) to a shell. */
export function Home({ room, live }: { room: Msg; live: boolean }) {
  const nodes = room.nodes ?? [];
  const [sel, setSel] = useState(() => Math.max(0, nodes.findIndex((n) => n.online)));
  const list = useRef<HTMLUListElement>(null);

  useEffect(() => {
    document.title = `tunn.sh · ${room.room}`;
  }, [room.room]);

  // A layout effect: keys work from the first paint (a passive effect runs later).
  useLayoutEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.metaKey || e.ctrlKey || e.altKey) return;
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
      <RoomHeader room={room} live={live} />
      <div class="body">
      {isSafari && !standalone && (
        <div class="notice">
          Safari deletes this browser's key after 7 days without a visit. Add this page to the Dock / Home Screen
          (Share → Add to Home Screen) to keep it, or you'll need to pair again.
        </div>
      )}
      {nodes.length > 0 && (
        <>
        <div class="label muted small">
          <span>{`Nodes · ${nodes.filter((n) => n.online).length}/${nodes.length} online`}</span>
          <a href={MESH_PATH} onClick={(e) => onLinkClick(e, MESH_PATH)}>
            Mesh
          </a>
        </div>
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
                  <span class="platform">
                    {n.online ? (n.platform ?? "") : "offline"}
                    {n.online && n.region && (
                      <span title={n.edge_id ? `tunnel held by edge ${n.edge_id}` : undefined}> · {n.region}</span>
                    )}
                  </span>
                  <span class={mux ? "shell mux" : "shell"} title={n.shell || "the login shell (default)"}>
                    {n.online ? shellLabel(n) : ""}
                  </span>
                </a>
              </li>
            );
          })}
        </ul>
        </>
      )}
      {nodes.length === 0 && (
        <p class="muted empty">
          No nodes yet. Connect one with <code>ssh {room.jump ?? "tunn.sh"} connect --daemon | sh</code>.
        </p>
      )}
      </div>
      <footer class="muted small">
        <span>↑/↓ enter · ⌘-click opens a new tab</span>
        <span>{room.me?.name}</span>
      </footer>
    </main>
  );
}
