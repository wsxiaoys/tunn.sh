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
  | "push"
  | "heartbeat"
  | "error";

export type DoneAlertMode = "off" | "long" | "always";

/** Alert preferences shared verbatim between connected-state alerts and offline push. */
export interface AlertPrefs {
  input: boolean;
  done: DoneAlertMode;
  permission: boolean;
  error: boolean;
  muted: string[];
}

/** Client → room push registration payload. */
export interface PushRegister {
  token: string;
  prefs: AlertPrefs;
}

/** Client → room liveness/visibility heartbeat (sent at most every 30 s). */
export interface WatchingHeartbeat {
  watching: string | null;
  visible: boolean;
}

export type ErrorCode =
  | "denied"
  | "revoked"
  | "pairing"
  | "offline"
  | "outdated"
  | "bad"
  | "limited"
  | "unavailable";

export interface Node {
  name: string;
  online: boolean;
  platform?: string;
  shell?: string;
  host_key?: string;
  streams?: string[];
  /** Absolute uploads root on the node (<dataDir>/uploads). */
  uploads?: string;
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
  prefs?: AlertPrefs;
  watching?: string | null;
  visible?: boolean;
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
/** Sent first instead of FrameOpen: the stream carries SFTP (v3) in FrameData both ways. */
export const FrameSFTP = 8;
/** Sent first instead of FrameOpen: the payload is a command line; FrameData carries its output and FrameExit its code. */
export const FrameExec = 14;
/** Sent first instead of FrameOpen: many commands share the stream, each named by a u32 id. Old nodes close it. */
export const FrameExecMux = 16;
/** Start one command on an exec mux: id u32, then the command line. */
export const FrameExecRun = 17;
/** One command's stdout and stderr: id u32, then bytes. */
export const FrameExecData = 18;
/** End one command: id u32, then exit code i32. */
export const FrameExecExit = 19;
/** Stop one command: id u32. */
export const FrameExecCancel = 20;
/** Sent first instead of FrameOpen: the stream carries a nested yamux session in FrameData both ways. Spike (proto/yamux-js). */
export const FrameMux = 21;
/**
 * Ask a terminal for its whole state; the node answers with a UTF-8 TermState
 * JSON object. Replaces the retired cwd (13) / stats (15) pair. Old nodes stay
 * silent.
 */
export const FrameState = 22;
/**
 * Drive the terminal's muxer tabs: UTF-8 JSON {action: "select" | "new" | "close", id?, workspace?}.
 * The node answers with one FrameState carrying the updated TermState.
 */
export const FrameTabAction = 23;
/** Register push token and alert prefs: UTF-8 PushRegister JSON. */
export const FramePush = 24;
/** Liveness/visibility heartbeat: UTF-8 WatchingHeartbeat JSON (at most every 30 s). */
export const FrameHeartbeat = 25;

/** OSC 7501 agent status: what a coding agent in a tab is doing. */
export interface AgentStatus {
  /** One of "idle" | "working" | "blocked" | "done" | "error". */
  state: "idle" | "working" | "blocked" | "done" | "error";
  /** Set only when state is "blocked". */
  kind?: "permission" | "question" | "auth";
  /** Short one-line human status message, absent when none was reported. */
  msg?: string;
}

/** One tab of the muxer a terminal runs (TermState.tabs). */
export interface TermTab {
  /** Opaque muxer-native identifier, the one select / close take back. */
  id: string;
  title: string;
  /** Set by herdr only. */
  workspace?: string;
  active: boolean;
  /** OSC 7501 agent status; absent on tmux tabs or tabs reporting none. */
  status?: AgentStatus;
  /**
   * Coding agent detected in this tab ("claude" | "codex" | "opencode" |
   * "pi" | "antigravity"), absent when none is proven and always absent on
   * tmux.
   */
  harness?: string;
}

/** A terminal's state, as FrameState carries it. */
export interface TermState {
  /** The focused tab's folder, "" / absent when unknown. */
  cwd?: string;
  /** Percentages 0–100, -1 for unknown. */
  stats?: { cpu: number; mem: number; disk: number };
  /** "tmux", "herdr", "zellij", or absent for a plain shell. */
  muxer?: string;
  /** OSC 7501 agent status of a plain shell; absent when a muxer is active or none is reported. */
  status?: AgentStatus;
  /** Coding agent behind a plain shell (muxer == ""); same values as TermTab.harness. */
  harness?: string;
  tabs?: TermTab[];
}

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

export function encodeExecRun(id: number, cmd: string): Uint8Array {
  const c = enc.encode(cmd);
  const b = new Uint8Array(4 + c.length);
  new DataView(b.buffer).setUint32(0, id);
  b.set(c, 4);
  return b;
}

export function encodeExecID(id: number): Uint8Array {
  const b = new Uint8Array(4);
  new DataView(b.buffer).setUint32(0, id);
  return b;
}

export function decodeExecData(b: Uint8Array): [number, Uint8Array] {
  if (b.length < 4) throw new Error("bad exec data frame");
  return [new DataView(b.buffer, b.byteOffset, 4).getUint32(0), b.subarray(4)];
}

export function decodeExecExit(b: Uint8Array): [number, number] {
  if (b.length !== 8) throw new Error("bad exec exit frame");
  const v = new DataView(b.buffer, b.byteOffset, 8);
  return [v.getUint32(0), v.getInt32(4)];
}
