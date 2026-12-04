import { describe, expect, it } from "vitest";
import {
  type ConversationMessage,
  type ConversationSnapshot,
  mergeInto,
  messageFromJson,
  sendResultFromJson,
  snapshotFromJson,
  toolSummary,
  unavailableSnapshot,
} from "../src/net/conversation";

function msg(id: string, role: "user" | "assistant", text: string): ConversationMessage {
  return { id, role, text, thinking: "", toolCalls: 0, ts: 0 };
}

function snap(overrides: Partial<ConversationSnapshot> = {}): ConversationSnapshot {
  return {
    available: true,
    tabId: "",
    harness: "claude",
    sessionId: "s1",
    model: "opus",
    cursor: "c1",
    reset: false,
    messages: [],
    ...overrides,
  };
}

describe("conversation domain", () => {
  it("mergeInto appends new messages by id", () => {
    const initial = [msg("m1", "user", "hi")];
    const next = mergeInto(
      initial,
      snap({ messages: [msg("m2", "assistant", "hello"), msg("m3", "user", "next")] }),
    );
    expect(next.map((m) => m.id)).toEqual(["m1", "m2", "m3"]);
    expect(next[1].text).toBe("hello");
    expect(next[2].text).toBe("next");
  });

  it("mergeInto updates an existing id in place without changing order", () => {
    const initial = [msg("m1", "user", "hi"), msg("m2", "assistant", "hel"), msg("m3", "user", "follow")];
    const next = mergeInto(
      initial,
      snap({ messages: [msg("m2", "assistant", "hello world"), msg("m4", "assistant", "done")] }),
    );
    expect(next.map((m) => m.id)).toEqual(["m1", "m2", "m3", "m4"]);
    expect(next[1].text).toBe("hello world");
    expect(next[3].text).toBe("done");
  });

  it("mergeInto starts a fresh list when reset is true", () => {
    const initial = [msg("old1", "user", "before"), msg("old2", "assistant", "reply")];
    const fresh = [msg("new1", "user", "after clear")];
    const next = mergeInto(initial, snap({ reset: true, messages: fresh }));
    expect(next).toEqual(fresh);
    expect(next).not.toBe(fresh);
  });

  it("mergeInto returns current unchanged when increment is empty", () => {
    const initial = [msg("m1", "user", "hi")];
    const next = mergeInto(initial, snap({ reset: false, messages: [] }));
    expect(next).toBe(initial);
  });

  it("messageFromJson rejects unknown roles and missing/empty ids", () => {
    expect(messageFromJson(null)).toBeNull();
    expect(messageFromJson({ role: "user", text: "hi" })).toBeNull();
    expect(messageFromJson({ id: "", role: "user", text: "hi" })).toBeNull();
    expect(messageFromJson({ id: "m1", role: "system", text: "hi" })).toBeNull();
    expect(
      messageFromJson({
        id: "m1",
        role: "assistant",
        text: "answer",
        thinking: "  hmm  ",
        toolCalls: 3,
        ts: 1700000000,
      }),
    ).toEqual({
      id: "m1",
      role: "assistant",
      text: "answer",
      thinking: "hmm",
      toolCalls: 3,
      ts: 1700000000,
    });
    expect(
      messageFromJson({
        id: "m2",
        role: "user",
        text: 123,
        thinking: null,
        toolCalls: -2,
        ts: "nope",
      }),
    ).toEqual({
      id: "m2",
      role: "user",
      text: "",
      thinking: "",
      toolCalls: 0,
      ts: 0,
    });
  });

  it("snapshotFromJson maps available:false and non-objects to unavailableSnapshot", () => {
    expect(snapshotFromJson(null)).toBe(unavailableSnapshot);
    expect(snapshotFromJson({ available: false, harness: "claude" })).toBe(unavailableSnapshot);
    const parsed = snapshotFromJson({
      available: true,
      tab_id: "t1",
      harness: "codex",
      session_id: "sess-1",
      model: "gpt-5",
      status: { state: "blocked", kind: "permission", msg: "Allow bash?" },
      cursor: "cur-9",
      reset: true,
      messages: [
        { id: "m1", role: "user", text: "go" },
        { id: "", role: "assistant", text: "bad" },
      ],
    });
    expect(parsed).toEqual({
      available: true,
      tabId: "t1",
      harness: "codex",
      sessionId: "sess-1",
      model: "gpt-5",
      status: { state: "blocked", kind: "permission", msg: "Allow bash?" },
      cursor: "cur-9",
      reset: true,
      messages: [msg("m1", "user", "go")],
    });
  });

  it("toolSummary formats 0, 1, and N tool calls", () => {
    expect(toolSummary(0)).toBe("");
    expect(toolSummary(-1)).toBe("");
    expect(toolSummary(1)).toBe("1 tool call");
    expect(toolSummary(4)).toBe("4 tool calls");
  });

  it("sendResultFromJson handles ok, bare error, and null replies", () => {
    expect(sendResultFromJson({ ok: true })).toEqual({ ok: true, error: "" });
    expect(sendResultFromJson({ error: "x" })).toEqual({ ok: false, error: "x" });
    expect(sendResultFromJson({ ok: false, error: "  busy  " })).toEqual({ ok: false, error: "busy" });
    expect(sendResultFromJson({ ok: false })).toEqual({
      ok: false,
      error: "The node refused the prompt.",
    });
    expect(sendResultFromJson(null)).toEqual({
      ok: false,
      error: "The node did not answer.",
    });
  });
});
