import { describe, expect, it } from "vitest";

import type { Node } from "../src/proto/webproto";
import { CARD_H, WIDE, clip, edgeLabel, edgesOf, layout } from "../src/views/topo";

const n = (name: string, edge_id?: string, region?: string, online = true): Node => ({ name, online, edge_id, region });

describe("edgesOf", () => {
  it("groups online nodes by holding edge, by region then id", () => {
    const edges = edgesOf([
      n("tinybox", "148e2a90f1", "nrt"),
      n("macbook", "6e82d1a5b0", "sin"),
      n("gpu-1", "6e82d1a5b0", "sin"),
      n("nas", "d891f02e77", "fra"),
      n("laptop", undefined, undefined, false),
    ]);
    expect(edges.map((e) => e.region)).toEqual(["fra", "nrt", "sin"]);
    expect(edges[2].nodes.map((x) => x.name)).toEqual(["gpu-1", "macbook"]);
    expect(edges.flatMap((e) => e.nodes).some((x) => x.name === "laptop")).toBe(false);
  });

  it("puts a single-edge relay's nodes in one group", () => {
    const edges = edgesOf([n("a"), n("b")]);
    expect(edges).toHaveLength(1);
    expect(edgeLabel(edges[0])).toEqual({ title: "relay", sub: "2 nodes" });
  });
});

describe("edgeLabel", () => {
  it("names the region with a short id", () => {
    expect(edgeLabel({ id: "6e82d1a5b0c4", region: "sin", nodes: [n("a")] })).toEqual({
      title: "sin",
      sub: "6e82d1a5 · 1 node",
    });
    expect(edgeLabel({ id: "6e82d1a5b0c4", region: "", nodes: [n("a")] }).title).toBe("6e82d1a5");
  });
});

describe("layout", () => {
  const edges = edgesOf([n("a", "e1", "sin"), n("b", "e1", "sin"), n("c", "e2", "nrt")]);
  it("draws one line per node, wide and narrow", () => {
    for (const w of [WIDE + 80, 340]) {
      const { placed, height } = layout(edges, w);
      expect(placed.flatMap((p) => p.links)).toHaveLength(3);
      for (const p of placed) for (const c of p.cards) expect(c.x + c.w).toBeLessThanOrEqual(w);
      const last = placed[placed.length - 1].cards.at(-1)!;
      expect(height).toBe(last.y + CARD_H);
    }
  });
  it("stacks the nodes under the edge on a phone", () => {
    const { placed } = layout(edges, 340);
    expect(placed[0].hub.w).toBe(340);
    expect(placed[0].cards[0].y).toBeGreaterThan(placed[0].hub.y + placed[0].hub.h);
  });
});

describe("clip", () => {
  it("keeps short text and cuts long text with an ellipsis", () => {
    expect(clip("gpu", 8)).toBe("gpu");
    expect(clip("a-very-long-name", 8)).toBe("a-very-…");
  });
});
