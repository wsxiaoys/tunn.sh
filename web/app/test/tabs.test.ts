import { describe, expect, it } from "vitest";
import { CtrlClient, type CtrlStream } from "../src/net/ctrl";
import { type AgentStatus, FrameData, type TermState } from "../src/proto/webproto";
import {
  agentStatusLabel,
  agentStatusSubtitle,
  defaultNewTabHarness,
  newTabHarnesses,
  tabDotClass,
  tabGroups,
  tabStripModel,
} from "../src/views/tabs";

const enc = new TextEncoder();
const dec = new TextDecoder();

class FakeCtrlStream implements CtrlStream {
  onFrame?: (type: number, payload: Uint8Array) => void;
  onClose?: () => void;
  sent: Array<[number, Uint8Array]> = [];
  closed = false;

  writeFrame(type: number, payload: Uint8Array) {
    this.sent.push([type, payload.slice()]);
  }

  close() {
    if (this.closed) return;
    this.closed = true;
    this.onClose?.();
  }

  emit(type: number, payload: Uint8Array) {
    this.onFrame?.(type, payload);
  }
}

describe("tabStripModel", () => {
  it("returns empty for null, missing tabs, or empty tabs", () => {
    expect(tabStripModel(null)).toEqual([]);
    expect(tabStripModel({})).toEqual([]);
    expect(tabStripModel({ tabs: [] })).toEqual([]);
  });

  it("maps N tabs with one active and a dot only where status exists", () => {
    const state: TermState = {
      muxer: "herdr",
      tabs: [
        { id: "t1", title: "shell", active: false },
        {
          id: "t2",
          title: "claude",
          active: true,
          harness: "claude",
          status: { state: "blocked", kind: "permission" },
        },
        { id: "t3", title: "logs", active: false },
      ],
    };

    const entries = tabStripModel(state);
    expect(entries).toHaveLength(3);
    expect(entries.filter((e) => e.active)).toHaveLength(1);
    expect(entries[1].active).toBe(true);
    expect(entries.map((e) => [e.id, e.title])).toEqual([
      ["t1", "shell"],
      ["t2", "claude"],
      ["t3", "logs"],
    ]);
    expect(entries[0].dot).toBe("");
    expect(entries[1].dot).toBe("warn");
    expect(entries[2].dot).toBe("");
    expect(entries[1].label).toBe("Needs permission");
    for (const e of entries) {
      expect(e.label.length).toBeGreaterThan(0);
    }
  });
});

describe("agent status labels and dots", () => {
  it("computes subtitle for every state and blocked kind, with msg winning", () => {
    expect(agentStatusSubtitle(undefined)).toBeNull();
    expect(agentStatusSubtitle({ state: "idle" })).toBeNull();
    expect(agentStatusSubtitle({ state: "idle", msg: "ignored when idle" })).toBeNull();
    expect(agentStatusSubtitle({ state: "working" })).toBeNull();
    expect(agentStatusSubtitle({ state: "working", msg: "Running tests" })).toBe("Running tests");
    expect(agentStatusSubtitle({ state: "done" })).toBeNull();
    expect(agentStatusSubtitle({ state: "done", msg: "Finished build" })).toBe("Finished build");
    expect(agentStatusSubtitle({ state: "error" })).toBeNull();
    expect(agentStatusSubtitle({ state: "error", msg: "Exit 1" })).toBe("Exit 1");
    expect(agentStatusSubtitle({ state: "blocked" })).toBe("Needs input");
    expect(agentStatusSubtitle({ state: "blocked", kind: "permission" })).toBe("Needs permission");
    expect(agentStatusSubtitle({ state: "blocked", kind: "question" })).toBe("Needs answer");
    expect(agentStatusSubtitle({ state: "blocked", kind: "auth" })).toBe("Needs sign-in");
    expect(agentStatusSubtitle({ state: "blocked", kind: "permission", msg: "Run rm -rf?" })).toBe(
      "Run rm -rf?",
    );
  });

  it("never produces an empty agentStatusLabel and maps all dot classes", () => {
    const cases: Array<[AgentStatus, string, "ok" | "warn" | "bad" | "muted"]> = [
      [{ state: "idle" }, "Idle", "muted"],
      [{ state: "working" }, "Working", "ok"],
      [{ state: "working", msg: "Indexing" }, "Indexing", "ok"],
      [{ state: "blocked" }, "Needs input", "warn"],
      [{ state: "blocked", kind: "permission" }, "Needs permission", "warn"],
      [{ state: "blocked", kind: "question" }, "Needs answer", "warn"],
      [{ state: "blocked", kind: "auth" }, "Needs sign-in", "warn"],
      [{ state: "blocked", kind: "auth", msg: "Sign in to GitHub" }, "Sign in to GitHub", "warn"],
      [{ state: "done" }, "Done", "muted"],
      [{ state: "error" }, "Error", "bad"],
    ];

    for (const [status, expectedLabel, expectedDot] of cases) {
      const label = agentStatusLabel(status);
      expect(label.length).toBeGreaterThan(0);
      expect(label).toBe(expectedLabel);
      expect(tabDotClass(status)).toBe(expectedDot);
    }
  });
});

describe("tabGroups", () => {
  it("returns one ungrouped list when no tab carries a workspace", () => {
    const state: TermState = {
      muxer: "tmux",
      tabs: [
        { id: "0", title: "vim", active: true },
        { id: "1", title: "zsh", active: false },
      ],
    };
    const groups = tabGroups(state);
    expect(groups).toHaveLength(1);
    expect(groups[0].workspace).toBeUndefined();
    expect(groups[0].tabs.map((t) => t.id)).toEqual(["0", "1"]);
  });

  it("groups by workspace in first-appearance order", () => {
    const state: TermState = {
      muxer: "herdr",
      tabs: [
        { id: "a1", title: "api", workspace: "backend", active: false },
        { id: "b1", title: "app", workspace: "frontend", active: true },
        { id: "a2", title: "db", workspace: "backend", active: false },
      ],
    };
    const groups = tabGroups(state);
    expect(groups.map((g) => g.workspace)).toEqual(["backend", "frontend"]);
    expect(groups[0].tabs.map((t) => t.id)).toEqual(["a1", "a2"]);
    expect(groups[1].tabs.map((t) => t.id)).toEqual(["b1"]);
  });

  it("returns empty for null or empty state", () => {
    expect(tabGroups(null)).toEqual([]);
    expect(tabGroups({ tabs: [] })).toEqual([]);
  });
});

describe("newTabHarnesses and defaultNewTabHarness", () => {
  it("lists Claude Code first and uses wire names (antigravity, never agy)", () => {
    expect(newTabHarnesses[0]).toEqual({ harness: "claude", label: "Claude Code" });
    const names = newTabHarnesses.map((h) => h.harness);
    expect(names).toEqual(["claude", "antigravity", "codex", "opencode", "pi"]);
    expect(names).not.toContain("agy");
  });

  it("follows precedence: focused tab > first tab with harness > shell > claude", () => {
    // Focused tab wins even when another tab and plain shell carry real values.
    expect(
      defaultNewTabHarness({
        harness: "pi",
        tabs: [
          { id: "t1", title: "one", active: false, harness: "codex" },
          { id: "t2", title: "two", active: true, harness: "antigravity" },
        ],
      }),
    ).toBe("antigravity");

    // First tab with a harness wins over plain shell when focused tab has none.
    expect(
      defaultNewTabHarness({
        harness: "pi",
        tabs: [
          { id: "t1", title: "one", active: true },
          { id: "t2", title: "two", active: false, harness: "opencode" },
          { id: "t3", title: "three", active: false, harness: "codex" },
        ],
      }),
    ).toBe("opencode");

    // Plain shell harness wins over fallback when no tab carries one.
    expect(
      defaultNewTabHarness({
        harness: "pi",
        tabs: [{ id: "t1", title: "one", active: true }],
      }),
    ).toBe("pi");

    // Fallback is "claude" when nothing carries a harness.
    expect(defaultNewTabHarness({ tabs: [{ id: "t1", title: "one", active: true }] })).toBe("claude");
    expect(defaultNewTabHarness(null)).toBe("claude");
  });
});

describe("tab wire protocol via CtrlClient", () => {
  it("sends exact JSON-lines ops for select, new with antigravity, and plain shell", async () => {
    const s = new FakeCtrlStream();
    const c = new CtrlClient(s);

    const pSelect = c.tabAction("select", { id: "t2" });
    expect(s.sent[1][0]).toBe(FrameData);
    expect(JSON.parse(dec.decode(s.sent[1][1]))).toEqual({
      op: "tab",
      action: "select",
      id: "t2",
    });
    s.emit(FrameData, enc.encode('{"tabs":[{"id":"t2","title":"two","active":true}]}\n'));
    expect(await pSelect).toEqual({ tabs: [{ id: "t2", title: "two", active: true }] });

    const pAntigravity = c.tabAction("new", { harness: "antigravity" });
    const agBody = JSON.parse(dec.decode(s.sent[2][1]));
    expect(agBody).toEqual({ op: "tab", action: "new", harness: "antigravity" });
    expect(agBody.harness).not.toBe("agy");
    s.emit(FrameData, enc.encode('{"tabs":[]}\n'));
    await pAntigravity;

    const pShell = c.tabAction("new", { harness: "", workspace: "ws-1" });
    const shellBody = JSON.parse(dec.decode(s.sent[3][1]));
    expect(shellBody).toEqual({ op: "tab", action: "new", workspace: "ws-1" });
    expect("harness" in shellBody).toBe(false);
    s.emit(FrameData, enc.encode('{"tabs":[]}\n'));
    await pShell;

    const pClose = c.tabAction("close", { id: "t2" });
    expect(JSON.parse(dec.decode(s.sent[4][1]))).toEqual({
      op: "tab",
      action: "close",
      id: "t2",
    });
    s.emit(FrameData, enc.encode('{"tabs":[]}\n'));
    await pClose;
  });
});
