// Domain model for a coding agent's conversation over the ctrl stream
// (mirrors flutter/lib/features/terminal/domain/conversation.dart).
import type { AgentStatus } from "../proto/webproto";

export type ConversationRole = "user" | "assistant";

export interface ConversationMessage {
  id: string;
  role: ConversationRole;
  text: string;
  thinking: string;
  toolCalls: number;
  ts: number;
}

export interface ConversationSnapshot {
  available: boolean;
  tabId: string;
  harness: string;
  sessionId: string;
  model: string;
  status?: AgentStatus;
  cursor: string;
  reset: boolean;
  messages: ConversationMessage[];
}

export interface ConversationSendResult {
  ok: boolean;
  error: string;
}

export const unavailableSnapshot: ConversationSnapshot = {
  available: false,
  tabId: "",
  harness: "",
  sessionId: "",
  model: "",
  cursor: "",
  reset: false,
  messages: [],
};

const VALID_STATES = new Set<AgentStatus["state"]>(["idle", "working", "blocked", "done", "error"]);
const VALID_KINDS = new Set<NonNullable<AgentStatus["kind"]>>(["permission", "question", "auth"]);

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

function parseStatus(v: unknown): AgentStatus | undefined {
  if (!isRecord(v)) return undefined;
  const state = v.state;
  if (typeof state !== "string" || !VALID_STATES.has(state as AgentStatus["state"])) return undefined;
  const out: AgentStatus = { state: state as AgentStatus["state"] };
  if (typeof v.kind === "string" && VALID_KINDS.has(v.kind as NonNullable<AgentStatus["kind"]>)) {
    out.kind = v.kind as NonNullable<AgentStatus["kind"]>;
  }
  if (typeof v.msg === "string" && v.msg.length > 0) {
    out.msg = v.msg;
  }
  return out;
}

/** Parses one `messages[]` entry, or null when it has no id or an unknown role. */
export function messageFromJson(v: unknown): ConversationMessage | null {
  if (!isRecord(v)) return null;
  const id = v.id;
  const role = v.role;
  if (typeof id !== "string" || id.length === 0) return null;
  if (role !== "user" && role !== "assistant") return null;
  const text = typeof v.text === "string" ? v.text : "";
  const thinking = typeof v.thinking === "string" ? v.thinking.trim() : "";
  const toolCalls =
    typeof v.toolCalls === "number" && Number.isFinite(v.toolCalls) && v.toolCalls > 0
      ? Math.trunc(v.toolCalls)
      : 0;
  const ts = typeof v.ts === "number" && Number.isFinite(v.ts) ? Math.trunc(v.ts) : 0;
  return { id, role, text, thinking, toolCalls, ts };
}

/** Formats the tool-call count row: "" for <= 0, "1 tool call", or "N tool calls". */
export function toolSummary(n: number): string {
  if (n <= 0) return "";
  if (n === 1) return "1 tool call";
  return `${n} tool calls`;
}

/** Parses one `conversation` fetch reply; non-objects or `available !== true` become `unavailableSnapshot`. */
export function snapshotFromJson(v: unknown): ConversationSnapshot {
  if (!isRecord(v) || v.available !== true) return unavailableSnapshot;
  const str = (key: string): string => {
    const val = v[key];
    return typeof val === "string" ? val : "";
  };
  const rawMessages = Array.isArray(v.messages) ? v.messages : [];
  const messages: ConversationMessage[] = [];
  for (const entry of rawMessages) {
    const parsed = messageFromJson(entry);
    if (parsed) messages.push(parsed);
  }
  const status = parseStatus(v.status);
  return {
    available: true,
    tabId: str("tab_id"),
    harness: str("harness"),
    sessionId: str("session_id"),
    model: str("model"),
    ...(status ? { status } : {}),
    cursor: str("cursor"),
    reset: v.reset === true,
    messages,
  };
}

/**
 * Folds a fetch reply into `current`: `snap.reset` replaces the list, an empty
 * increment returns `current` unchanged, otherwise incoming messages replace
 * matching `id`s in place and append when new.
 */
export function mergeInto(
  current: ConversationMessage[],
  snap: ConversationSnapshot,
): ConversationMessage[] {
  if (snap.reset) return [...snap.messages];
  if (snap.messages.length === 0) return current;
  const merged = [...current];
  const index = new Map<string, number>();
  for (let i = 0; i < merged.length; i++) {
    index.set(merged[i].id, i);
  }
  for (const msg of snap.messages) {
    const at = index.get(msg.id);
    if (at !== undefined) {
      merged[at] = msg;
    } else {
      index.set(msg.id, merged.length);
      merged.push(msg);
    }
  }
  return merged;
}

/** Parses a `conversation` send reply (`{ok:true}`, `{ok:false,error}`, or bare `{error}`). */
export function sendResultFromJson(v: unknown): ConversationSendResult {
  if (!isRecord(v)) return { ok: false, error: "The node did not answer." };
  if (v.ok === true) return { ok: true, error: "" };
  const err = v.error;
  if (typeof err === "string" && err.trim().length > 0) {
    return { ok: false, error: err.trim() };
  }
  return { ok: false, error: "The node refused the prompt." };
}

/** Trims and collapses runs of whitespace to one space for pending-bubble matching. */
export function normalizePromptEdit(text: string): string {
  return text.trim().replace(/\s+/g, " ");
}
