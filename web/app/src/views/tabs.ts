// Pure view-model helpers for the desktop muxer tab strip.
// Kept DOM- and Preact-free so unit tests run directly in Node.
import type { AgentStatus, TermState } from "../proto/webproto";

export type TabDot = "" | "ok" | "warn" | "bad" | "muted";

export interface TabEntry {
  id: string;
  title: string;
  active: boolean;
  workspace?: string;
  harness?: string;
  dot: TabDot;
  label: string;
}

export interface TabGroup {
  workspace?: string;
  tabs: TabEntry[];
}

export interface HarnessChoice {
  harness: string;
  label: string;
}

/**
 * Coding agents a new tab can start, in menu order (Claude Code leads as the
 * fallback default; the rest follow alphabetical by label). Wire values match
 * the node's fixed launch list.
 */
export const newTabHarnesses: readonly HarnessChoice[] = [
  { harness: "claude", label: "Claude Code" },
  { harness: "antigravity", label: "Antigravity" },
  { harness: "codex", label: "Codex" },
  { harness: "opencode", label: "OpenCode" },
  { harness: "pi", label: "Pi" },
];

const KNOWN_HARNESSES = new Set(newTabHarnesses.map((c) => c.harness));

function knownHarness(harness?: string): string {
  return harness && KNOWN_HARNESSES.has(harness) ? harness : "claude";
}

/**
 * One-line status detail for an agent: its reported message, or a short reason
 * for a blocked state. Null when idle or when there is nothing extra to say.
 */
export function agentStatusSubtitle(status?: AgentStatus): string | null {
  if (!status || status.state === "idle") return null;
  if (status.msg) return status.msg;
  if (status.state !== "blocked") return null;
  switch (status.kind) {
    case "permission":
      return "Needs permission";
    case "question":
      return "Needs answer";
    case "auth":
      return "Needs sign-in";
    default:
      return "Needs input";
  }
}

/** Human label for an agent status; never empty. */
export function agentStatusLabel(status: AgentStatus): string {
  const sub = agentStatusSubtitle(status);
  if (sub) return sub;
  switch (status.state) {
    case "idle":
      return "Idle";
    case "working":
      return "Working";
    case "blocked":
      return "Needs input";
    case "done":
      return "Done";
    case "error":
      return "Error";
  }
}

/** Dot colour class for an agent status. */
export function tabDotClass(status: AgentStatus): "ok" | "warn" | "bad" | "muted" {
  switch (status.state) {
    case "working":
      return "ok";
    case "blocked":
      return "warn";
    case "error":
      return "bad";
    case "idle":
    case "done":
      return "muted";
  }
}

/** Flat tab-strip entries derived from a node's TermState. */
export function tabStripModel(state: TermState | null): TabEntry[] {
  const tabs = state?.tabs;
  if (!tabs || tabs.length === 0) return [];
  return tabs.map((t) => ({
    id: t.id,
    title: t.title,
    active: t.active,
    ...(t.workspace !== undefined ? { workspace: t.workspace } : {}),
    ...(t.harness !== undefined ? { harness: t.harness } : {}),
    dot: t.status ? tabDotClass(t.status) : "",
    label: t.status ? agentStatusLabel(t.status) : t.title || t.id,
  }));
}

/**
 * Groups tabs by workspace in first-appearance order when any tab carries one;
 * otherwise returns a single group with workspace undefined.
 */
export function tabGroups(state: TermState | null): TabGroup[] {
  const entries = tabStripModel(state);
  if (entries.length === 0) return [];
  if (!entries.some((t) => !!t.workspace)) {
    return [{ tabs: entries }];
  }
  const order: string[] = [];
  const byWs = new Map<string, TabEntry[]>();
  for (const entry of entries) {
    const key = entry.workspace ?? "";
    let list = byWs.get(key);
    if (!list) {
      list = [];
      byWs.set(key, list);
      order.push(key);
    }
    list.push(entry);
  }
  return order.map((key) => ({
    ...(key ? { workspace: key } : {}),
    tabs: byWs.get(key)!,
  }));
}

/**
 * Default harness for a new tab: the focused tab's harness, else the first tab
 * carrying one, else the plain shell's harness, else "claude".
 */
export function defaultNewTabHarness(state: TermState | null): string {
  const tabs = state?.tabs ?? [];
  const active = tabs.find((t) => t.active);
  if (active?.harness) return knownHarness(active.harness);
  for (const tab of tabs) {
    if (tab.harness) return knownHarness(tab.harness);
  }
  if (state?.harness) return knownHarness(state.harness);
  return "claude";
}
