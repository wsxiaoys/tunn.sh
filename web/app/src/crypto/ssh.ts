// ssh-ed25519 public keys in authorized_keys form, and SHA256 fingerprints
// (same strings the TUI shows).
import { sha256 } from "@noble/hashes/sha2.js";
import { concat, fromB64, toB64 } from "./bytes";

const enc = new TextEncoder();
const KEY_TYPE = "ssh-ed25519";

function sshString(b: Uint8Array): Uint8Array {
  const len = new Uint8Array(4);
  new DataView(len.buffer).setUint32(0, b.length);
  return concat(len, b);
}

/** Wire blob of an Ed25519 public key. */
export function wireKey(pub: Uint8Array): Uint8Array {
  return concat(sshString(enc.encode(KEY_TYPE)), sshString(pub));
}

/** "ssh-ed25519 AAAA…" */
export function authorizedKey(pub: Uint8Array): string {
  return `${KEY_TYPE} ${toB64(wireKey(pub))}`;
}

/** Parses "ssh-ed25519 AAAA… [comment]" into the raw 32-byte key. */
export function parseAuthorizedKey(line: string): Uint8Array {
  const parts = line.trim().split(/\s+/);
  if (parts[0] !== KEY_TYPE || !parts[1]) throw new Error("not an ssh-ed25519 key");
  const blob = fromB64(parts[1]);
  const v = new DataView(blob.buffer, blob.byteOffset, blob.byteLength);
  const tlen = v.getUint32(0);
  const type = new TextDecoder().decode(blob.subarray(4, 4 + tlen));
  if (type !== KEY_TYPE) throw new Error("not an ssh-ed25519 key");
  const klen = v.getUint32(4 + tlen);
  const key = blob.subarray(8 + tlen, 8 + tlen + klen);
  if (key.length !== 32) throw new Error("bad ed25519 key");
  return new Uint8Array(key);
}

/** "SHA256:…" (unpadded base64), like ssh-keygen -l. */
export function fingerprint(pub: Uint8Array): string {
  return "SHA256:" + toB64(sha256(wireKey(pub))).replace(/=+$/, "");
}
