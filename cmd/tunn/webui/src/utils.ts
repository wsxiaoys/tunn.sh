import type { DialSessionRecord, InboundSessionRecord } from "./api";

export const MAX_VISIBLE_INTERFACES = 5;
export const COPY_FEEDBACK_MS = 1400;
export const STATUS_POLL_MS = 3000;

export function shortenHomePath(p: string): string {
  if (!p) return "";
  return p.replace(/^\/(?:Users|home)\/[^/]+\//, "~/");
}

export function capitalize(s: string): string {
  if (!s) return "";
  return s.charAt(0).toUpperCase() + s.slice(1);
}

const NODE_PANEL_PORT = 22879;
const SINGLE_LABEL_NODE_RE = /^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$/i;

export function nodePanelUrl(name: string): string | null {
  if (!name || !SINGLE_LABEL_NODE_RE.test(name)) {
    return null;
  }
  return `http://${name.toLowerCase()}.tunn:${NODE_PANEL_PORT}/`;
}

export function isSafeTunnHTTPURL(raw: string): boolean {
  try {
    const u = new URL(raw);
    const host = u.hostname.toLowerCase();
    if (
      u.protocol !== "http:" ||
      !host.endsWith(".tunn") ||
      u.username ||
      u.password
    ) {
      return false;
    }
    const label = host.slice(0, -".tunn".length);
    return SINGLE_LABEL_NODE_RE.test(label);
  } catch {
    return false;
  }
}

const ASCII_CTRL_RE = /[\u0000-\u001f\u007f]/;
const LOOPBACK_HTTP_URL_RE =
  /^http:\/\/(127\.0\.0\.1|localhost):([1-9]\d{0,4})(?:[/?#]|$)/i;

export function isSafeLoopbackHTTPURL(raw: string): string | null {
  if (typeof raw !== "string" || raw.length === 0 || ASCII_CTRL_RE.test(raw)) {
    return null;
  }
  const trimmed = raw.trim();
  const m = LOOPBACK_HTTP_URL_RE.exec(trimmed);
  if (!m) {
    return null;
  }
  const port = Number(m[2]);
  if (!Number.isInteger(port) || port < 1 || port > 65535) {
    return null;
  }
  try {
    const u = new URL(trimmed);
    const host = u.hostname.toLowerCase();
    if (
      u.protocol !== "http:" ||
      (host !== "127.0.0.1" && host !== "localhost") ||
      u.username !== "" ||
      u.password !== ""
    ) {
      return null;
    }
    return u.href;
  } catch {
    return null;
  }
}

export function extensionOpenUrl(
  meta?: Record<string, unknown> | null,
): string | null {
  if (!meta || typeof meta !== "object" || Array.isArray(meta)) {
    return null;
  }
  const rawUrl = meta.url;
  if (rawUrl !== undefined && rawUrl !== null && rawUrl !== "") {
    return typeof rawUrl === "string" ? isSafeLoopbackHTTPURL(rawUrl) : null;
  }
  const rawPort = meta.port;
  if (
    typeof rawPort === "number" &&
    Number.isInteger(rawPort) &&
    rawPort >= 1 &&
    rawPort <= 65535
  ) {
    return `http://127.0.0.1:${rawPort}/`;
  }
  return null;
}

export function clearPromptQueryParam(): void {
  const url = new URL(window.location.href);
  if (url.searchParams.has("rewrite_prompt")) {
    url.searchParams.delete("rewrite_prompt");
    window.history.replaceState({}, "", url.pathname + url.search + url.hash);
  }
}

export function errorMessage(err: unknown): string {
  if (err instanceof Error) return err.message;
  return String(err);
}

export type PillVariant = "ok" | "warn" | "err" | "muted" | "signal" | "info";

export function exitStatusVariant(status: string): PillVariant {
  switch (status) {
    case "direct":
    case "direct-wan":
      return "ok";
    case "peer-relay":
      return "signal";
    case "UDP blocked":
      return "warn";
    default:
      return "muted";
  }
}

export function formatExitPathHeadline(
  enabled?: boolean,
  status?: string,
): { label: string; variant: PillVariant } {
  if (!enabled) {
    return { label: "LOCAL EGRESS", variant: "muted" };
  }
  switch (status) {
    case "direct":
    case "direct-wan":
      return { label: "DIRECT QUIC", variant: "ok" };
    case "peer-relay":
      return { label: "AMP · GENEVE", variant: "signal" };
    case "UDP blocked":
      return { label: "UDP BLOCKED", variant: "warn" };
    default:
      return { label: (status || "IDLE").toUpperCase(), variant: "muted" };
  }
}

export function formatExitNodeOption(n: {
  name: string;
  status: string;
  nat?: string;
}): string {
  const parts: string[] = [];
  parts.push(n.status || "offline");
  if (n.nat && n.nat.toLowerCase() === "symmetric") {
    parts.push("symmetric NAT");
  }
  return `${n.name} (${parts.join(", ")})`;
}

export function formatDirectLine(
  nat?: string,
  directPort?: number,
  candidates?: number,
): string {
  const parts: string[] = [];
  if (nat) {
    parts.push(nat);
  }
  if (directPort) {
    parts.push(`udp :${directPort}`);
  }
  let line = parts.join(" · ");
  if (candidates && candidates > 0) {
    line = line
      ? `${line} (${candidates} candidates)`
      : `${candidates} candidates`;
  }
  return line;
}

export function formatSince(raw?: string): string {
  if (!raw) return "";
  const ms = Date.parse(raw);
  if (Number.isNaN(ms)) return raw;
  return new Date(ms).toLocaleString();
}

export function formatUptime(raw?: string): string {
  if (!raw) return "";
  const ms = Date.parse(raw);
  if (Number.isNaN(ms)) return "";
  const sec = Math.max(0, Math.floor((Date.now() - ms) / 1000));
  if (sec >= 86400) {
    const d = Math.floor(sec / 86400);
    const h = Math.floor((sec % 86400) / 3600);
    return `${d}d ${h}h`;
  }
  if (sec >= 3600) {
    const h = Math.floor(sec / 3600);
    const m = Math.floor((sec % 3600) / 60);
    return `${h}h ${m}m`;
  }
  if (sec >= 60) {
    const m = Math.floor(sec / 60);
    const s = sec % 60;
    return `${m}m ${s}s`;
  }
  return `${sec}s`;
}

export function formatRouteBadge(route?: string, amp?: boolean): string {
  switch (route) {
    case "direct-lan":
      return "SSH · LAN";
    case "direct-wan":
    case "direct":
      return "SSH · DIRECT";
    case "peer-relay":
      return amp ? "SSH · AMP" : "SSH · PEER";
    case "relay":
      return "SSH · RELAY";
    default:
      return "SSH · ACTIVE";
  }
}

export function formatInboundBadge(service?: string, route?: string): string {
  const svc = (service || "ssh").toUpperCase();
  let rt = "ACTIVE";
  switch (route) {
    case "direct-lan":
      rt = "DIRECT LAN";
      break;
    case "direct-wan":
    case "direct":
      rt = "DIRECT WAN";
      break;
    case "peer-relay":
      rt = "PEER RELAY";
      break;
    case "relay":
      rt = "RELAY";
      break;
    default:
      if (route) rt = route.toUpperCase();
      break;
  }
  return `IN · ${svc} · ${rt}`;
}

const MAX_TOOLTIP_SESSIONS = 6;

function isPositiveRtt(rtt?: number): rtt is number {
  return typeof rtt === "number" && Number.isFinite(rtt) && rtt > 0;
}

export interface AggregatedDialSession {
  key: string;
  label: string;
  count: number;
  rttMs?: number;
  minRttMs?: number;
  maxRttMs?: number;
  text: string;
  title: string;
}

export function aggregateDialSessions(
  sessions: DialSessionRecord[],
): AggregatedDialSession[] {
  const groups = new Map<
    string,
    {
      label: string;
      sessions: DialSessionRecord[];
      minRttMs?: number;
      maxRttMs?: number;
    }
  >();

  for (const s of sessions) {
    const label = formatRouteBadge(s.route, s.amp);
    let group = groups.get(label);
    if (!group) {
      group = { label, sessions: [] };
      groups.set(label, group);
    }
    group.sessions.push(s);
    if (isPositiveRtt(s.rtt_ms)) {
      group.minRttMs =
        group.minRttMs === undefined
          ? s.rtt_ms
          : Math.min(group.minRttMs, s.rtt_ms);
      group.maxRttMs =
        group.maxRttMs === undefined
          ? s.rtt_ms
          : Math.max(group.maxRttMs, s.rtt_ms);
    }
  }

  return Array.from(groups.values()).map((g) => {
    const count = g.sessions.length;
    const rttMs = g.minRttMs;
    const countSuffix = count > 1 ? ` \u00d7${count}` : "";
    const rttSuffix = rttMs !== undefined ? ` · ${rttMs}ms` : "";
    const text = `${g.label}${countSuffix}${rttSuffix}`;

    const parts: string[] = [
      `${count} outbound ${count === 1 ? "session" : "sessions"} (${g.label})`,
    ];
    if (g.minRttMs !== undefined) {
      if (g.maxRttMs !== undefined && g.maxRttMs !== g.minRttMs) {
        parts.push(`RTT ${g.minRttMs}\u2013${g.maxRttMs}ms`);
      } else if (count > 1) {
        parts.push(`RTT ${g.minRttMs}ms`);
      }
    }

    const details = g.sessions.slice(0, MAX_TOOLTIP_SESSIONS).map((s) => {
      const pidLabel = `PID ${s.pid}`;
      return isPositiveRtt(s.rtt_ms) ? `${pidLabel} (${s.rtt_ms}ms)` : pidLabel;
    });
    const remaining = count - details.length;
    if (remaining > 0) {
      details.push(`+${remaining} more`);
    }
    if (details.length > 0) {
      parts.push(details.join(", "));
    }

    return {
      key: g.label,
      label: g.label,
      count,
      rttMs,
      minRttMs: g.minRttMs,
      maxRttMs: g.maxRttMs,
      text,
      title: parts.join(" · "),
    };
  });
}

export interface AggregatedInboundSession {
  key: string;
  label: string;
  count: number;
  text: string;
  title: string;
}

export function aggregateInboundSessions(
  sessions: InboundSessionRecord[],
): AggregatedInboundSession[] {
  const groups = new Map<
    string,
    {
      label: string;
      service: string;
      route: string;
      count: number;
    }
  >();

  for (const s of sessions) {
    const label = formatInboundBadge(s.service, s.route);
    const existing = groups.get(label);
    if (existing) {
      existing.count += 1;
    } else {
      groups.set(label, {
        label,
        service: (s.service || "ssh").toUpperCase(),
        route: s.route || "active",
        count: 1,
      });
    }
  }

  return Array.from(groups.values()).map((g) => {
    const text = g.count > 1 ? `${g.label} \u00d7${g.count}` : g.label;
    const title = `${g.count} inbound ${g.service} ${g.count === 1 ? "session" : "sessions"} (${g.route})`;
    return {
      key: g.label,
      label: g.label,
      count: g.count,
      text,
      title,
    };
  });
}
