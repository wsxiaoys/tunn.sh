// DOM-free controller for the web Chat view: polling, incremental merge,
// optimistic send, and blocked/error state.
import type { AgentStatus } from "../proto/webproto";
import {
  type ConversationMessage,
  type ConversationSnapshot,
  mergeInto,
  normalizePromptEdit,
  sendResultFromJson,
  snapshotFromJson,
} from "./conversation";

/** Where a chat controller reads and sends prompts (TermSession satisfies it). */
export interface ConversationSource {
  fetchConversation(opts: { tabId?: string; cursor?: string; sessionId?: string }): Promise<unknown>;
  sendPrompt(text: string, opts?: { tabId?: string }): Promise<unknown>;
}

export type ChatPhase = "loading" | "ready" | "unavailable" | "failed";

interface PendingPrompt {
  message: ConversationMessage;
  normalized: string;
  usersBefore: number;
  sameTextBefore: number;
  polls: number;
}

const PENDING_MAX_POLLS = 30;
const BLOCKED_NOTE = "Waiting in terminal — open the terminal to answer.";

export class ChatController {
  private _phase: ChatPhase = "loading";
  private _snapshot: ConversationSnapshot | null = null;
  private _baseMessages: ConversationMessage[] = [];
  private _pending: PendingPrompt[] = [];
  private _note = "";
  private _sending = false;
  private _draft = "";
  private _tabId: string;
  private _epoch = 0;
  private _fetchingEpoch = -1;
  private _pendingSeq = 0;
  private _disposed = false;

  constructor(
    private readonly source: ConversationSource,
    private readonly onChanged: () => void,
    tabId = "",
  ) {
    this._tabId = tabId;
  }

  get phase(): ChatPhase {
    return this._phase;
  }

  get messages(): ConversationMessage[] {
    if (this._pending.length === 0) return this._baseMessages;
    return [...this._baseMessages, ...this._pending.map((p) => p.message)];
  }

  get snapshot(): ConversationSnapshot | null {
    return this._snapshot;
  }

  get harness(): string {
    return this._snapshot?.harness ?? "";
  }

  get model(): string {
    return this._snapshot?.model ?? "";
  }

  get status(): AgentStatus | undefined {
    return this._snapshot?.status;
  }

  get blocked(): boolean {
    return this.status?.state === "blocked";
  }

  get note(): string {
    return this._note;
  }

  get sending(): boolean {
    return this._sending;
  }

  get draft(): string {
    return this._draft;
  }

  get sendDisabled(): boolean {
    return this.blocked || this._sending || this._draft.trim() === "";
  }

  setDraft(text: string): void {
    if (text === this._draft) return;
    this._draft = text;
    if (this._note) this._note = "";
    this.onChanged();
  }

  /** Performs one conversation fetch and folds the reply into the current state. */
  async poll(): Promise<void> {
    if (this._disposed || this._fetchingEpoch === this._epoch) return;
    const epoch = this._epoch;
    this._fetchingEpoch = epoch;
    const prev = this._snapshot;
    let raw: unknown = null;
    try {
      raw = await this.source.fetchConversation({
        tabId: this._tabId,
        cursor: prev?.cursor ?? "",
        sessionId: prev?.sessionId ?? "",
      });
    } catch {
      raw = null;
    } finally {
      if (this._fetchingEpoch === epoch) this._fetchingEpoch = -1;
    }
    if (this._disposed || epoch !== this._epoch) return;
    if (raw === null || raw === undefined) {
      if (prev === null && this._phase !== "failed") {
        this._phase = "failed";
        this.onChanged();
      }
      return;
    }
    const snap = snapshotFromJson(raw);
    if (!snap.available) {
      this._phase = "unavailable";
      this._snapshot = null;
      this._baseMessages = [];
      this._pending = [];
      this.onChanged();
      return;
    }
    const merged = mergeInto(this._baseMessages, snap);
    const pending = confirmPending(this._pending, merged, snap.reset);
    this._snapshot = snap;
    this._baseMessages = merged;
    this._pending = pending;
    this._phase = "ready";
    this.onChanged();
  }

  /** Sends the current draft optimistically; refuses locally when blank, sending, or blocked. */
  async send(): Promise<void> {
    if (this._disposed || this._sending) return;
    if (this.blocked) {
      this._note = BLOCKED_NOTE;
      this.onChanged();
      return;
    }
    const text = this._draft;
    if (text.trim() === "") return;

    const normalized = normalizePromptEdit(text);
    const allUsers = this.messages.filter((m) => m.role === "user");
    const usersBefore = allUsers.length;
    const sameTextBefore = allUsers.filter((m) => normalizePromptEdit(m.text) === normalized).length;
    const pendingId = `pending:${++this._pendingSeq}`;
    const pendingItem: PendingPrompt = {
      message: {
        id: pendingId,
        role: "user",
        text,
        thinking: "",
        toolCalls: 0,
        ts: Math.floor(Date.now() / 1000),
      },
      normalized,
      usersBefore,
      sameTextBefore,
      polls: 0,
    };

    this._sending = true;
    this._note = "";
    this._draft = "";
    this._pending = [...this._pending, pendingItem];
    this.onChanged();

    const epoch = this._epoch;
    let raw: unknown = null;
    try {
      raw = await this.source.sendPrompt(text, { tabId: this._tabId });
    } catch {
      raw = null;
    }
    this._sending = false;
    if (this._disposed || epoch !== this._epoch) return;

    const result = sendResultFromJson(raw);
    if (result.ok) {
      this._note = "";
      this.onChanged();
      await this.poll();
      return;
    }

    this._pending = this._pending.filter((p) => p.message.id !== pendingId);
    if (this._draft === "") this._draft = text;
    this._note = result.error;
    this.onChanged();
  }

  /** Switches the followed tab: drops stale replies, resets state, and polls again. */
  retarget(tabId: string): void {
    this._tabId = tabId;
    this._epoch++;
    this._snapshot = null;
    this._baseMessages = [];
    this._pending = [];
    this._phase = "loading";
    this._note = "";
    this.onChanged();
    void this.poll();
  }

  /** Prevents any in-flight reply from mutating state after unmount. */
  dispose(): void {
    this._disposed = true;
    this._epoch++;
  }
}

function confirmPending(
  pending: PendingPrompt[],
  messages: ConversationMessage[],
  reset: boolean,
): PendingPrompt[] {
  if (pending.length === 0) return pending;
  const users = messages.filter((m) => m.role === "user").map((m) => normalizePromptEdit(m.text));
  const left: PendingPrompt[] = [];
  const confirmedByText = new Map<string, number>();

  for (const prompt of pending) {
    const text = prompt.normalized;
    const sameText = users.filter((u) => u === text).length;
    let done: boolean;
    if (reset) {
      const taken = confirmedByText.get(text) ?? 0;
      done = sameText > taken;
      if (done) confirmedByText.set(text, taken + 1);
    } else {
      done = sameText > prompt.sameTextBefore || users.length > prompt.usersBefore;
    }
    if (done || prompt.polls + 1 >= PENDING_MAX_POLLS) continue;
    left.push({
      ...prompt,
      polls: prompt.polls + 1,
      usersBefore: reset ? users.length + left.length : prompt.usersBefore,
      sameTextBefore: reset
        ? sameText + left.filter((p) => p.normalized === text).length
        : prompt.sameTextBefore,
    });
  }
  return left;
}
