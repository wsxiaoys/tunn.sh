// What a relay error means for the page (PLAN-M4 §3 / PLAN-M11 M11-D29).
//
// The relay fails closed on every surface, but it says *why*: `revoked` and
// `denied` are answers about this browser's key, so the page stops. `unavailable`
// is the opposite — the relay could not read its room directory, so it has no
// answer about the key at all; a store blip must be retried, not dead-ended.
import type { ErrorCode } from "../proto/webproto";

export type ErrorAction = "revoked" | "unpaired" | "failed" | "retry";

/**
 * Routes a relay error to a screen. `unavailable` (a store read that failed)
 * is treated like a dropped socket: reconnect with backoff. `revoked`/`denied`
 * keep their own handling; everything else is fatal for this page load.
 */
export function errorAction(code: ErrorCode | undefined, hasToken: boolean): ErrorAction {
  switch (code) {
    case "revoked":
      return "revoked";
    case "denied":
      return hasToken ? "failed" : "unpaired";
    case "unavailable":
      return "retry";
    default:
      return "failed";
  }
}
