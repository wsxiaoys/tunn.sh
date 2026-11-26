// The relay WebSocket sign-in both sockets use: the challenge/hello handshake
// that proves the device key, and JSON message parsing.
import { fromB64, toB64 } from "../crypto/bytes";
import { type Device, sign } from "../crypto/device";
import { type Msg, signInMessage } from "../proto/webproto";

export function send(ws: WebSocket, m: Msg) {
  ws.send(JSON.stringify(m));
}

/** Answers the challenge with the device key (signs nonce, our origin, the relay's host). */
export function hello(ws: WebSocket, d: Device, nonceB64: string, token?: string, label?: string) {
  const sig = sign(d, signInMessage(fromB64(nonceB64), location.origin, new URL(ws.url).host));
  send(ws, { type: "hello", key: d.key, sig: toB64(sig), token, label });
}

export function parse(ev: MessageEvent): Msg | null {
  if (typeof ev.data !== "string") return null;
  try {
    return JSON.parse(ev.data) as Msg;
  } catch {
    return null;
  }
}
