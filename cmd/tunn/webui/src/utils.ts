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

export type PillVariant = "ok" | "warn" | "muted";

export function exitStatusVariant(status: string): PillVariant {
  switch (status) {
    case "direct":
    case "direct-wan":
    case "peer-relay":
      return "ok";
    case "UDP blocked":
      return "warn";
    default:
      return "muted";
  }
}

export function formatExitNodeOption(n: {
  name: string;
  online: boolean;
  nat?: string;
}): string {
  const parts: string[] = [];
  parts.push(n.online ? "online" : "offline");
  if (n.nat && n.nat.toLowerCase() === "symmetric") {
    parts.push("symmetric NAT");
  }
  return `${n.name} (${parts.join(", ")})`;
}
