// The room's mesh topology from the room snapshot alone: the edges holding
// its nodes' tunnels (webproto.Node region/edge_id) and the nodes under each.
// Only real data: no edge↔edge links (no per-peer counter exists), and no
// session counts (the snapshot carries none).
import type { Node } from "../proto/webproto";

export interface Edge {
  /** The edge id ("" on a single-edge relay). */
  id: string;
  /** Its region label ("" = none given). */
  region: string;
  nodes: Node[];
}

/** The online nodes grouped by holding edge, by region then id; nodes by name. */
export function edgesOf(nodes: Node[]): Edge[] {
  const by = new Map<string, Edge>();
  for (const n of nodes) {
    if (!n.online) continue;
    const id = n.edge_id ?? "";
    let e = by.get(id);
    if (!e) by.set(id, (e = { id, region: n.region ?? "", nodes: [] }));
    if (!e.region && n.region) e.region = n.region;
    e.nodes.push(n);
  }
  const out = [...by.values()];
  for (const e of out) e.nodes.sort((a, b) => cmp(a.name, b.name));
  return out.sort((a, b) => cmp(a.region, b.region) || cmp(a.id, b.id));
}

const cmp = (a: string, b: string) => (a < b ? -1 : a > b ? 1 : 0);

/** An edge id's prefix: enough to tell edges apart. */
export function shortEdge(id: string): string {
  return id.slice(0, 8);
}

/** An edge's label and secondary line. */
export function edgeLabel(e: Edge): { title: string; sub: string } {
  const count = e.nodes.length === 1 ? "1 node" : `${e.nodes.length} nodes`;
  if (e.region) return { title: e.region, sub: e.id ? `${shortEdge(e.id)} · ${count}` : count };
  if (e.id) return { title: shortEdge(e.id), sub: count };
  return { title: "relay", sub: count };
}

/** s cut to n characters with an ellipsis. */
export function clip(s: string, n: number): string {
  return s.length <= n ? s : s.slice(0, Math.max(n - 1, 1)) + "…";
}

// ── layout ──────────────────────────────────────────────────────────────────

export interface Box {
  x: number;
  y: number;
  w: number;
  h: number;
}

export interface Placed {
  edge: Edge;
  hub: Box;
  cards: Box[];
  /** SVG path data, one per node: the line from the edge to the node's card. */
  links: string[];
}

export const HUB_H = 56;
export const CARD_H = 50;
const GAP = 8;
const GROUP_GAP = 28;
/** Below this width the graph is a tree (edge above, nodes indented beneath). */
export const WIDE = 520;

/**
 * Lays the topology out for a width: wide, each edge is a hub on the left
 * with curves to its node cards on the right; narrow (a phone), the hub
 * spans the width and its nodes hang beneath it on a spine. Same groups and
 * order either way.
 */
export function layout(edges: Edge[], width: number): { placed: Placed[]; height: number } {
  const wide = width >= WIDE;
  const placed: Placed[] = [];
  let y = 0;
  for (const edge of edges) {
    const n = edge.nodes.length;
    const stack = n * CARD_H + (n - 1) * GAP;
    const cards: Box[] = [];
    const links: string[] = [];
    let hub: Box;
    if (wide) {
      const hubW = 168;
      const cardW = Math.min(300, Math.round(width * 0.48));
      const cardX = width - cardW;
      const h = Math.max(HUB_H, stack);
      hub = { x: 0, y: y + (h - HUB_H) / 2, w: hubW, h: HUB_H };
      const top = y + (h - stack) / 2;
      const x0 = hubW;
      const y0 = hub.y + HUB_H / 2;
      const mid = (x0 + cardX) / 2;
      for (let i = 0; i < n; i++) {
        const c = { x: cardX, y: top + i * (CARD_H + GAP), w: cardW, h: CARD_H };
        cards.push(c);
        const y1 = c.y + CARD_H / 2;
        links.push(`M${x0} ${y0} C${mid} ${y0} ${mid} ${y1} ${cardX} ${y1}`);
      }
      y += h;
    } else {
      const indent = 28;
      const spine = 14;
      hub = { x: 0, y, w: width, h: HUB_H };
      const top = y + HUB_H + GAP;
      for (let i = 0; i < n; i++) {
        const c = { x: indent, y: top + i * (CARD_H + GAP), w: width - indent, h: CARD_H };
        cards.push(c);
        const y1 = c.y + CARD_H / 2;
        links.push(`M${spine} ${y + HUB_H} V${y1 - 6} Q${spine} ${y1} ${spine + 6} ${y1} H${indent}`);
      }
      y = top + stack;
    }
    placed.push({ edge, hub, cards, links });
    y += GROUP_GAP;
  }
  return { placed, height: Math.max(y - GROUP_GAP, 0) };
}
