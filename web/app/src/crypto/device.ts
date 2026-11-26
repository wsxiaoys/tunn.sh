// The browser's device identity (PLAN-M4 §3): an Ed25519 seed in IndexedDB,
// used to sign in to the relay and, in X25519 form, as the Noise initiator.
// Also keeps the pinned node host keys (trust on first use, like known_hosts).
import { ed25519 } from "@noble/curves/ed25519.js";
import { authorizedKey, fingerprint } from "./ssh";

const DB = "tunn";
const STORE = "kv";

function db(): Promise<IDBDatabase> {
  return new Promise((resolve, reject) => {
    const req = indexedDB.open(DB, 1);
    req.onupgradeneeded = () => req.result.createObjectStore(STORE);
    req.onsuccess = () => resolve(req.result);
    req.onerror = () => reject(req.error);
  });
}

async function get<T>(key: string): Promise<T | undefined> {
  const d = await db();
  return new Promise((resolve, reject) => {
    const req = d.transaction(STORE).objectStore(STORE).get(key);
    req.onsuccess = () => resolve(req.result as T | undefined);
    req.onerror = () => reject(req.error);
  });
}

async function put(key: string, value: unknown): Promise<void> {
  const d = await db();
  return new Promise((resolve, reject) => {
    const tx = d.transaction(STORE, "readwrite");
    tx.objectStore(STORE).put(value, key);
    tx.oncomplete = () => resolve();
    tx.onerror = () => reject(tx.error);
  });
}

async function del(key: string): Promise<void> {
  const d = await db();
  return new Promise((resolve, reject) => {
    const tx = d.transaction(STORE, "readwrite");
    tx.objectStore(STORE).delete(key);
    tx.oncomplete = () => resolve();
    tx.onerror = () => reject(tx.error);
  });
}

export interface Device {
  seed: Uint8Array; // Ed25519 secret key
  pub: Uint8Array;
  key: string; // "ssh-ed25519 AAAA…"
  fingerprint: string;
}

function fromSeed(seed: Uint8Array): Device {
  const pub = ed25519.getPublicKey(seed);
  return { seed, pub, key: authorizedKey(pub), fingerprint: fingerprint(pub) };
}

/** The stored device, if any. */
export async function loadDevice(): Promise<Device | null> {
  const seed = await get<Uint8Array>("device-seed");
  return seed ? fromSeed(new Uint8Array(seed)) : null;
}

/** The stored device, or a new one. */
export async function loadOrCreateDevice(): Promise<Device> {
  const d = await loadDevice();
  if (d) return d;
  const seed = ed25519.utils.randomSecretKey();
  await put("device-seed", seed);
  void navigator.storage?.persist?.(); // ask the browser not to evict the key
  return fromSeed(seed);
}

/** Forget this browser's identity (after being removed from the room). */
export async function forgetDevice(): Promise<void> {
  await del("device-seed");
}

export function sign(d: Device, msg: Uint8Array): Uint8Array {
  return ed25519.sign(msg, d.seed);
}

// ── settings ──────────────────────────────────────────────────────────────

export async function getSetting(name: string): Promise<string | undefined> {
  return get<string>("setting:" + name);
}

export async function setSetting(name: string, value: string): Promise<void> {
  await put("setting:" + name, value);
}

// ── pinned host keys ──────────────────────────────────────────────────────

export type PinResult = "new" | "match" | "changed";

/** Checks node's host key against the pin for (room, node); pins it if new. */
export async function checkPin(room: string, node: string, hostKey: string): Promise<PinResult> {
  const k = `pin:${room}/${node}`;
  const pinned = await get<string>(k);
  if (pinned === undefined) {
    await put(k, hostKey);
    return "new";
  }
  return pinned === hostKey ? "match" : "changed";
}

/** Accepts a changed host key after the user confirmed. */
export async function repin(room: string, node: string, hostKey: string): Promise<void> {
  await put(`pin:${room}/${node}`, hostKey);
}

/** "chrome-macos" from the user agent. */
export function deviceLabel(ua = navigator.userAgent): string {
  const browser = /Edg\//.test(ua)
    ? "edge"
    : /Firefox\//.test(ua)
      ? "firefox"
      : /Chrome\//.test(ua)
        ? "chrome"
        : /Safari\//.test(ua)
          ? "safari"
          : "browser";
  const os = /iPhone|iPad/.test(ua)
    ? "ios"
    : /Android/.test(ua)
      ? "android"
      : /Mac OS X|Macintosh/.test(ua)
        ? "macos"
        : /Windows/.test(ua)
          ? "windows"
          : /Linux/.test(ua)
            ? "linux"
            : "";
  return os ? `${browser}-${os}` : browser;
}
