// Mirrors internal/webproto (the Go package is the source of truth).

export const VERSION = 1;

export const PATH_CONTROL = "/v1/control";
export const PATH_STREAM = "/v1/stream";

export const SIGN_IN_CONTEXT = "tunn-relay-v1\0";
export const NOISE_PROLOGUE = "tunn-web-v1";
export const MAX_NOISE_MSG = 65535;
export const MAX_DATA = 16 * 1024;

const enc = new TextEncoder();

/** What a device signs on each WebSocket: context ‖ nonce ‖ origin ‖ 0 ‖ relay host. */
export function signInMessage(nonce: Uint8Array, origin: string, host: string): Uint8Array {
  const c = enc.encode(SIGN_IN_CONTEXT);
  const o = enc.encode(origin);
  const h = enc.encode(host);
  const out = new Uint8Array(c.length + nonce.length + o.length + 1 + h.length);
  out.set(c, 0);
  out.set(nonce, c.length);
  out.set(o, c.length + nonce.length);
  out.set(h, c.length + nonce.length + o.length + 1);
  return out;
}

export type MsgType =
  | "challenge"
  | "hello"
  | "pending"
  | "welcome"
  | "room"
  | "open"
  | "ready"
  | "error";

export type ErrorCode =
  | "denied"
  | "revoked"
  | "pairing"
  | "offline"
  | "outdated"
  | "bad"
  | "limited";

export interface Node {
  name: string;
  online: boolean;
  platform?: string;
  shell?: string;
  host_key?: string;
  streams?: string[];
}

/** One relay message; []byte fields are base64 strings in JSON. */
export interface Msg {
  type: MsgType;
  nonce?: string;
  key?: string;
  sig?: string;
  token?: string;
  label?: string;
  fingerprint?: string;
  room?: string;
  name?: string;
  gen?: number;
  me?: { name: string };
  jump?: string;
  nodes?: Node[];
  node?: string;
  error?: string;
  code?: ErrorCode;
}

// Frames inside Noise: first plaintext byte.
export const FrameOpen = 1;
export const FrameData = 2;
export const FrameResize = 3;
export const FrameExit = 4;
export const FramePing = 5;
export const FramePong = 6;
export const FrameError = 7;
// File uploads: the node saves the file and answers with its path.
export const FrameFileStart = 8; // id u32, size u64, name
export const FrameFileData = 9; // id u32, bytes
export const FrameFileEnd = 10; // id u32
export const FrameFileDone = 11; // id u32, saved path
export const FrameFileFail = 12; // id u32, message

/** The largest file a node accepts. */
export const MAX_FILE = 64 << 20;

export interface Size {
  cols: number;
  rows: number;
}

export function encodeSize(s: Size): Uint8Array {
  const b = new Uint8Array(4);
  const v = new DataView(b.buffer);
  v.setUint16(0, s.cols);
  v.setUint16(2, s.rows);
  return b;
}

export function decodeExit(b: Uint8Array): number {
  if (b.length !== 4) throw new Error("bad exit frame");
  return new DataView(b.buffer, b.byteOffset, 4).getInt32(0);
}

export function encodeExit(code: number): Uint8Array {
  const b = new Uint8Array(4);
  new DataView(b.buffer).setInt32(0, code);
  return b;
}

export function encodeFileStart(id: number, size: number, name: string): Uint8Array {
  const n = new TextEncoder().encode(name);
  const b = new Uint8Array(12 + n.length);
  const v = new DataView(b.buffer);
  v.setUint32(0, id);
  v.setBigUint64(4, BigInt(size));
  b.set(n, 12);
  return b;
}

/** The payload of FrameFileData / End / Done / Fail: an upload id, then bytes. */
export function encodeFileMsg(id: number, p: Uint8Array = new Uint8Array(0)): Uint8Array {
  const b = new Uint8Array(4 + p.length);
  new DataView(b.buffer).setUint32(0, id);
  b.set(p, 4);
  return b;
}

export function decodeFileMsg(b: Uint8Array): { id: number; payload: Uint8Array } {
  if (b.length < 4) throw new Error("bad file frame");
  return { id: new DataView(b.buffer, b.byteOffset, 4).getUint32(0), payload: b.subarray(4) };
}
