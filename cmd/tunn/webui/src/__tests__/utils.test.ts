import { describe, expect, it } from "vitest";
import {
  aggregateDialSessions,
  aggregateInboundSessions,
  formatDirectLine,
  formatSince,
  isSafeTunnHTTPURL,
  nodePanelUrl,
} from "../utils";
import { makeDial, makeInbound } from "./testHelpers";

describe("aggregateDialSessions", () => {
  it("returns an empty array for no sessions", () => {
    expect(aggregateDialSessions([])).toEqual([]);
  });

  it("keeps single-session formatting unchanged without ×1", () => {
    const withRtt = aggregateDialSessions([
      makeDial({ pid: 101, route: "direct-wan", rtt_ms: 283 }),
    ]);
    expect(withRtt).toHaveLength(1);
    expect(withRtt[0]).toMatchObject({
      key: "SSH · DIRECT",
      label: "SSH · DIRECT",
      count: 1,
      rttMs: 283,
      minRttMs: 283,
      maxRttMs: 283,
      text: "SSH · DIRECT · 283ms",
      title: "1 outbound session (SSH · DIRECT) · PID 101 (283ms)",
    });

    const withoutRtt = aggregateDialSessions([
      makeDial({ pid: 102, route: "relay", rtt_ms: 0 }),
    ]);
    expect(withoutRtt[0]).toMatchObject({
      count: 1,
      rttMs: undefined,
      text: "SSH · RELAY",
      title: "1 outbound session (SSH · RELAY) · PID 102",
    });
  });

  it("groups by route badge in first-seen order and picks min positive RTT", () => {
    const groups = aggregateDialSessions([
      makeDial({ pid: 1, route: "direct-wan", rtt_ms: 284 }),
      makeDial({ pid: 2, route: "peer-relay", amp: true, rtt_ms: 0 }),
      makeDial({ pid: 3, route: "direct", rtt_ms: 283 }),
      makeDial({ pid: 4, route: "relay" }),
      makeDial({ pid: 5, route: "peer-relay", amp: true, rtt_ms: 139 }),
      makeDial({ pid: 6, route: "relay", rtt_ms: -5 }),
      makeDial({ pid: 7, route: "relay", rtt_ms: Number.NaN }),
    ]);

    expect(groups.map((g) => g.text)).toEqual([
      "SSH · DIRECT ×2 · 283ms",
      "SSH · AMP ×2 · 139ms",
      "SSH · RELAY ×3",
    ]);
    expect(groups[0].minRttMs).toBe(283);
    expect(groups[0].maxRttMs).toBe(284);
    expect(groups[0].title).toBe(
      "2 outbound sessions (SSH · DIRECT) · RTT 283–284ms · PID 1 (284ms), PID 3 (283ms)",
    );
    expect(groups[1].title).toBe(
      "2 outbound sessions (SSH · AMP) · RTT 139ms · PID 2, PID 5 (139ms)",
    );
    expect(groups[2].rttMs).toBeUndefined();
    expect(groups[2].title).toBe(
      "3 outbound sessions (SSH · RELAY) · PID 4, PID 6, PID 7",
    );
  });

  it("truncates tooltip per-session list concisely when a group has many sessions", () => {
    const many = Array.from({ length: 10 }, (_, i) =>
      makeDial({ pid: 2000 + i, route: "direct-wan", rtt_ms: 50 + i }),
    );
    const [group] = aggregateDialSessions(many);
    expect(group.text).toBe("SSH · DIRECT ×10 · 50ms");
    expect(group.title).toContain("10 outbound sessions (SSH · DIRECT)");
    expect(group.title).toContain("RTT 50–59ms");
    expect(group.title).toContain("PID 2005 (55ms), +4 more");
    expect(group.title).not.toContain("PID 2006");
  });
});

describe("aggregateInboundSessions", () => {
  it("returns an empty array for no sessions", () => {
    expect(aggregateInboundSessions([])).toEqual([]);
  });

  it("keeps single-session formatting unchanged without ×1", () => {
    const [group] = aggregateInboundSessions([
      makeInbound({ id: "ssh-1", service: "ssh", route: "direct-lan" }),
    ]);
    expect(group).toEqual({
      key: "IN · SSH · DIRECT LAN",
      label: "IN · SSH · DIRECT LAN",
      count: 1,
      text: "IN · SSH · DIRECT LAN",
      title: "1 inbound SSH session (direct-lan)",
    });
  });

  it("groups duplicate (service, route) badges in first-seen order with ×N suffix", () => {
    const groups = aggregateInboundSessions([
      makeInbound({ id: "s1", service: "ssh", route: "direct-wan" }),
      makeInbound({ id: "e1", service: "exit", route: "peer-relay" }),
      makeInbound({ id: "s2", service: "ssh", route: "direct-wan" }),
      makeInbound({ id: "s3", service: "ssh", route: "direct" }),
      makeInbound({ id: "u1", service: "", route: undefined }),
      makeInbound({ id: "u2", service: "ssh", route: undefined }),
    ]);

    expect(groups).toEqual([
      {
        key: "IN · SSH · DIRECT WAN",
        label: "IN · SSH · DIRECT WAN",
        count: 3,
        text: "IN · SSH · DIRECT WAN ×3",
        title: "3 inbound SSH sessions (direct-wan)",
      },
      {
        key: "IN · EXIT · PEER RELAY",
        label: "IN · EXIT · PEER RELAY",
        count: 1,
        text: "IN · EXIT · PEER RELAY",
        title: "1 inbound EXIT session (peer-relay)",
      },
      {
        key: "IN · SSH · ACTIVE",
        label: "IN · SSH · ACTIVE",
        count: 2,
        text: "IN · SSH · ACTIVE ×2",
        title: "2 inbound SSH sessions (active)",
      },
    ]);
  });
});

describe("formatDirectLine & formatSince", () => {
  it("formats direct path and since timestamps for edge cases", () => {
    expect(formatDirectLine("", 0, 0)).toBe("");
    expect(formatDirectLine("", 0, 3)).toBe("3 candidates");
    expect(formatDirectLine("", 54321, 0)).toBe("udp :54321");
    expect(formatDirectLine("cone", 0, 1)).toBe("cone (1 candidates)");
    expect(formatDirectLine("symmetric", 40000, 2)).toBe(
      "symmetric · udp :40000 (2 candidates)",
    );
    expect(formatSince("")).toBe("");
    expect(formatSince("not-a-date")).toBe("not-a-date");
    expect(formatSince("2026-04-01T10:30:00Z")).not.toBe("");
  });
});

describe("nodePanelUrl", () => {
  it("validates nodePanelUrl for single-label names and rejects invalid inputs", () => {
    expect(nodePanelUrl("alpha")).toBe("http://alpha.tunn:22879/");
    expect(nodePanelUrl("Build-Box-1")).toBe("http://build-box-1.tunn:22879/");
    expect(nodePanelUrl("a")).toBe("http://a.tunn:22879/");
    expect(nodePanelUrl("")).toBeNull();
    expect(nodePanelUrl("-leading")).toBeNull();
    expect(nodePanelUrl("trailing-")).toBeNull();
    expect(nodePanelUrl("a.b")).toBeNull();
    expect(nodePanelUrl("alpha.tunn")).toBeNull();
    expect(nodePanelUrl("alpha/path")).toBeNull();
    expect(nodePanelUrl("alpha:123")).toBeNull();
    expect(nodePanelUrl("bad name")).toBeNull();
  });
});

describe("isSafeTunnHTTPURL", () => {
  it("accepts http:// single-label <node>.tunn URLs case-insensitively", () => {
    expect(isSafeTunnHTTPURL("http://alpha.tunn:22879/")).toBe(true);
    expect(isSafeTunnHTTPURL("http://Build-Box-1.TUNN:8080/app?q=1")).toBe(true);
    expect(isSafeTunnHTTPURL("HTTP://A.TUNN")).toBe(true);
  });

  it("rejects bare .tunn, multi-label hosts, invalid labels, non-http, credentials, and malformed URLs", () => {
    expect(isSafeTunnHTTPURL("http://.tunn:22879/")).toBe(false);
    expect(isSafeTunnHTTPURL("http://..tunn:22879/")).toBe(false);
    expect(isSafeTunnHTTPURL("http://a.b.tunn:22879/")).toBe(false);
    expect(isSafeTunnHTTPURL("http://A.B.TUNN:22879/")).toBe(false);
    expect(isSafeTunnHTTPURL("http://-leading.tunn:22879/")).toBe(false);
    expect(isSafeTunnHTTPURL("http://trailing-.tunn:22879/")).toBe(false);
    expect(isSafeTunnHTTPURL("http://alpha.tunn./")).toBe(false);
    expect(isSafeTunnHTTPURL("https://alpha.tunn:22879/")).toBe(false);
    expect(isSafeTunnHTTPURL("http://user@alpha.tunn:22879/")).toBe(false);
    expect(isSafeTunnHTTPURL("http://:pass@alpha.tunn:22879/")).toBe(false);
    expect(isSafeTunnHTTPURL("http://example.com/")).toBe(false);
    expect(isSafeTunnHTTPURL("javascript:alert(1)")).toBe(false);
    expect(isSafeTunnHTTPURL("")).toBe(false);
  });
});
