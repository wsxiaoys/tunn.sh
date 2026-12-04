import { describe, expect, it } from "vitest";
import { ChatController, type ConversationSource } from "../src/net/chat";

class FakeConversationSource implements ConversationSource {
  fetchReplies: unknown[] = [];
  fetchCalls: Array<{ tabId?: string; cursor?: string; sessionId?: string }> = [];
  sendReply: unknown = { ok: true };
  sendCalls: Array<{ text: string; tabId?: string }> = [];

  async fetchConversation(opts: {
    tabId?: string;
    cursor?: string;
    sessionId?: string;
  }): Promise<unknown> {
    this.fetchCalls.push({ ...opts });
    if (this.fetchReplies.length > 1) return this.fetchReplies.shift();
    return this.fetchReplies[0] ?? null;
  }

  async sendPrompt(text: string, opts?: { tabId?: string }): Promise<unknown> {
    this.sendCalls.push({ text, tabId: opts?.tabId });
    return this.sendReply;
  }
}

describe("ChatController", () => {
  it("disables composer on blocked status and refuses send locally", async () => {
    const src = new FakeConversationSource();
    src.fetchReplies = [
      {
        available: true,
        harness: "claude",
        session_id: "s1",
        cursor: "c1",
        status: { state: "blocked", kind: "permission", msg: "Approve tool" },
        reset: true,
        messages: [{ id: "m1", role: "user", text: "run tests" }],
      },
    ];
    let changes = 0;
    const ctrl = new ChatController(src, () => {
      changes++;
    });

    await ctrl.poll();
    ctrl.setDraft("hello");

    expect(ctrl.blocked).toBe(true);
    expect(ctrl.sendDisabled).toBe(true);

    await ctrl.send();

    expect(src.sendCalls).toEqual([]);
    expect(ctrl.note).toMatch(/Waiting in terminal/i);
    expect(ctrl.draft).toBe("hello");
    expect(changes).toBeGreaterThan(0);
  });

  it("shows the error verbatim when sendPrompt replies with {error}", async () => {
    const src = new FakeConversationSource();
    src.fetchReplies = [
      {
        available: true,
        harness: "claude",
        session_id: "s1",
        cursor: "c1",
        status: { state: "idle" },
        reset: true,
        messages: [{ id: "m1", role: "assistant", text: "ready" }],
      },
    ];
    src.sendReply = { error: "boom" };
    const ctrl = new ChatController(src, () => {});

    await ctrl.poll();
    ctrl.setDraft("please fix it");
    expect(ctrl.sendDisabled).toBe(false);

    await ctrl.send();

    expect(src.sendCalls).toEqual([{ text: "please fix it", tabId: "" }]);
    expect(ctrl.note).toBe("boom");
    expect(ctrl.draft).toBe("please fix it");
    expect(ctrl.messages.map((m) => m.id)).toEqual(["m1"]);
  });

  it("marks phase unavailable and clears messages on available:false", async () => {
    const src = new FakeConversationSource();
    src.fetchReplies = [
      {
        available: true,
        harness: "claude",
        session_id: "s1",
        cursor: "c1",
        reset: true,
        messages: [{ id: "m1", role: "user", text: "hi" }],
      },
      { available: false },
    ];
    const ctrl = new ChatController(src, () => {});

    await ctrl.poll();
    expect(ctrl.phase).toBe("ready");
    expect(ctrl.messages.length).toBe(1);

    await ctrl.poll();
    expect(ctrl.phase).toBe("unavailable");
    expect(ctrl.messages).toEqual([]);
    expect(ctrl.snapshot).toBeNull();
  });

  it("merges increments across consecutive poll calls", async () => {
    const src = new FakeConversationSource();
    src.fetchReplies = [
      {
        available: true,
        harness: "claude",
        session_id: "s1",
        cursor: "c1",
        reset: true,
        messages: [{ id: "m1", role: "user", text: "hi" }],
      },
      {
        available: true,
        harness: "claude",
        session_id: "s1",
        cursor: "c2",
        reset: false,
        messages: [{ id: "m2", role: "assistant", text: "hello back", toolCalls: 2 }],
      },
    ];
    const ctrl = new ChatController(src, () => {});

    await ctrl.poll();
    await ctrl.poll();

    expect(src.fetchCalls[1]).toEqual({ tabId: "", cursor: "c1", sessionId: "s1" });
    expect(ctrl.messages.map((m) => m.id)).toEqual(["m1", "m2"]);
    expect(ctrl.messages[1].toolCalls).toBe(2);
  });
});
