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

export function isSafeTunnHTTPURL(raw: string): boolean {
  try {
    const u = new URL(raw);
    return (
      u.protocol === "http:" &&
      u.hostname.toLowerCase().endsWith(".tunn") &&
      !u.username &&
      !u.password
    );
  } catch {
    return false;
  }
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
    case "direct-lan":
      return "ok";
    case "peer-relay":
    case "amp":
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
    case "direct-lan":
    case "direct-wan":
      return { label: "DIRECT QUIC", variant: "ok" };
    case "peer-relay":
    case "amp":
      return { label: "AMP · GENEVE", variant: "signal" };
    case "UDP blocked":
      return { label: "UDP BLOCKED", variant: "warn" };
    case "connecting":
      return { label: "CONNECTING", variant: "warn" };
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
