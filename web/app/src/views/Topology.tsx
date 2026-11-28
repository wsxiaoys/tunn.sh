import { useEffect, useLayoutEffect, useRef, useState } from "preact/hooks";
import type { Msg } from "../proto/webproto";
import { navigate, nodePath, onLinkClick } from "../router";
import { RoomHeader } from "./Home";
import { CARD_H, HUB_H, clip, edgeLabel, edgesOf, layout } from "./topo";

// Monospace advance at the card font sizes: ~0.6em.
const charW = (px: number) => px * 0.6;

/**
 * The room's mesh topology: each edge holding one of the room's node tunnels,
 * with lines to the nodes it holds. Drawn from the room snapshot only, so it
 * shows no edge↔edge links and no session counts (neither is in the data).
 */
export function Topology({ room, live }: { room: Msg; live: boolean }) {
  const nodes = room.nodes ?? [];
  const edges = edgesOf(nodes);
  const online = edges.reduce((k, e) => k + e.nodes.length, 0);
  const offline = nodes.filter((n) => !n.online).map((n) => n.name);
  const box = useRef<HTMLDivElement>(null);
  const [width, setWidth] = useState(600);

  useEffect(() => {
    document.title = `tunn.sh · ${room.room} · mesh`;
  }, [room.room]);

  useLayoutEffect(() => {
    const el = box.current;
    if (!el) return;
    const measure = () => setWidth(Math.max(240, Math.floor(el.clientWidth)));
    measure();
    const ro = new ResizeObserver(measure);
    ro.observe(el);
    return () => ro.disconnect();
  }, []);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape" && !e.metaKey && !e.ctrlKey && !e.altKey) navigate("/");
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  const { placed, height } = layout(edges, width);
  const plural = (n: number, w: string) => `${n} ${w}${n === 1 ? "" : "s"}`;

  return (
    <main class="home topo">
      <RoomHeader room={room} live={live} />
      <div class="body">
        <div class="label muted small">
          <span>{`Mesh · ${plural(edges.length, "edge")} · ${online}/${nodes.length} online`}</span>
          <a href="/" onClick={(e) => onLinkClick(e, "/")}>
            Nodes
          </a>
        </div>
        <div class="graph" ref={box}>
          {edges.length === 0 ? (
            <p class="muted empty">No nodes online. A node appears under the edge holding its tunnel.</p>
          ) : (
            <svg
              width={width}
              height={height}
              viewBox={`0 0 ${width} ${height}`}
              role="img"
              aria-label={`Mesh topology: ${plural(edges.length, "edge")}, ${plural(online, "node")} online`}
            >
              {placed.map((p) => (
                <g key={p.edge.id} class="edge-group">
                  {p.links.map((d, i) => (
                    <path key={i} class="link" d={d} />
                  ))}
                  <Hub {...p.hub} label={edgeLabel(p.edge)} id={p.edge.id} />
                  {p.edge.nodes.map((n, i) => {
                    const c = p.cards[i];
                    const href = nodePath(n.name);
                    return (
                      <a key={n.name} href={href} class="card" onClick={(e) => onLinkClick(e as MouseEvent, href)}>
                        <rect x={c.x + 0.5} y={c.y + 0.5} width={c.w - 1} height={CARD_H - 1} rx={10} />
                        <circle class="dot" cx={c.x + 18} cy={c.y + CARD_H / 2} r={3.5} />
                        <text class="name" x={c.x + 32} y={c.y + 21}>
                          {clip(n.name, Math.floor((c.w - 44) / charW(14)))}
                        </text>
                        <text class="sub" x={c.x + 32} y={c.y + 38}>
                          {clip(n.platform ?? "", Math.floor((c.w - 44) / charW(12)))}
                        </text>
                      </a>
                    );
                  })}
                </g>
              ))}
            </svg>
          )}
        </div>
        {offline.length > 0 && <p class="muted small aside">{`Offline · ${offline.join(" · ")}`}</p>}
        <p class="muted small aside">
          Each line joins a node to the edge holding its tunnel. Links between edges are not shown.
        </p>
      </div>
      <footer class="muted small">
        <span>esc back</span>
        <span>{room.me?.name}</span>
      </footer>
    </main>
  );
}

function Hub(p: { x: number; y: number; w: number; h: number; id: string; label: { title: string; sub: string } }) {
  return (
    <g class="hub">
      {p.id && <title>{`edge ${p.id}`}</title>}
      <rect x={p.x} y={p.y} width={p.w} height={HUB_H} rx={12} />
      <text class="title" x={p.x + 16} y={p.y + 24}>
        {clip(p.label.title, Math.floor((p.w - 32) / charW(15)))}
      </text>
      <text class="sub" x={p.x + 16} y={p.y + 42}>
        {clip(p.label.sub, Math.floor((p.w - 32) / charW(12)))}
      </text>
    </g>
  );
}
