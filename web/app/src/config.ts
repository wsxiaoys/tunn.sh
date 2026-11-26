import { getSetting, setSetting } from "./crypto/device";

export const DEFAULT_RELAY = (import.meta.env.VITE_RELAY as string | undefined) ?? "wss://relay.tunn.sh";

/** The relay: ?relay= (dev), else the one this browser paired with, else the default. */
export async function relayURL(): Promise<string> {
  const q = new URLSearchParams(location.search).get("relay");
  if (q) return q;
  return (await getSetting("relay")) ?? DEFAULT_RELAY;
}

/** Remembers the relay named by a pairing link. */
export async function rememberRelay(url: string): Promise<void> {
  if (!/^wss?:\/\//.test(url)) throw new Error("bad relay URL");
  await setSetting("relay", url);
}
