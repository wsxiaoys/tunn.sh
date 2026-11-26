// Noise_IK_25519_ChaChaPoly_SHA256 (Noise spec rev 34), both roles, with
// Ed25519 identities used in X25519 form. Mirrors internal/webnoise; the
// shared vectors in testdata/webproto check they agree byte for byte.
//
// Wire: every Noise message is a 2-byte big-endian length + the message.
// Transport plaintext = frame type byte + payload.
import { chacha20poly1305 } from "@noble/ciphers/chacha.js";
import { ed25519, x25519 } from "@noble/curves/ed25519.js";
import { hmac } from "@noble/hashes/hmac.js";
import { sha256 } from "@noble/hashes/sha2.js";
import { concat } from "./bytes";
import { MAX_NOISE_MSG, NOISE_PROLOGUE } from "../proto/webproto";

const PROTOCOL = "Noise_IK_25519_ChaChaPoly_SHA256"; // exactly 32 bytes
const enc = new TextEncoder();

export interface KeyPair {
  priv: Uint8Array; // X25519 scalar
  pub: Uint8Array;
}

/** X25519 key pair of an Ed25519 secret key (32-byte seed). */
export function keyPairFromEd25519(seed: Uint8Array): KeyPair {
  const priv = ed25519.utils.toMontgomerySecret(seed);
  return { priv, pub: x25519.getPublicKey(priv) };
}

/** X25519 public key of an Ed25519 public key. */
export function x25519FromEd25519(pub: Uint8Array): Uint8Array {
  return ed25519.utils.toMontgomery(pub);
}

function keyPairFromX(priv: Uint8Array): KeyPair {
  return { priv, pub: x25519.getPublicKey(priv) };
}

function dh(priv: Uint8Array, pub: Uint8Array): Uint8Array {
  return x25519.getSharedSecret(priv, pub);
}

function nonce12(n: bigint): Uint8Array {
  const b = new Uint8Array(12);
  new DataView(b.buffer).setBigUint64(4, n, true);
  return b;
}

/** Noise HKDF with two outputs. */
function hkdf2(ck: Uint8Array, ikm: Uint8Array): [Uint8Array, Uint8Array] {
  const temp = hmac(sha256, ck, ikm);
  const o1 = hmac(sha256, temp, Uint8Array.of(1));
  const o2 = hmac(sha256, temp, concat(o1, Uint8Array.of(2)));
  return [o1, o2];
}

export class CipherState {
  private n = 0n;
  constructor(private readonly k: Uint8Array) {}
  encrypt(ad: Uint8Array, pt: Uint8Array): Uint8Array {
    const ct = chacha20poly1305(this.k, nonce12(this.n), ad).encrypt(pt);
    this.n++;
    return ct;
  }
  decrypt(ad: Uint8Array, ct: Uint8Array): Uint8Array {
    const pt = chacha20poly1305(this.k, nonce12(this.n), ad).decrypt(ct);
    this.n++;
    return pt;
  }
}

class Symmetric {
  h: Uint8Array;
  ck: Uint8Array;
  k: CipherState | null = null;
  constructor() {
    this.h = enc.encode(PROTOCOL);
    this.ck = this.h;
  }
  mixHash(d: Uint8Array) {
    this.h = sha256(concat(this.h, d));
  }
  mixKey(ikm: Uint8Array) {
    const [ck, k] = hkdf2(this.ck, ikm);
    this.ck = ck;
    this.k = new CipherState(k);
  }
  encryptAndHash(pt: Uint8Array): Uint8Array {
    const ct = this.k ? this.k.encrypt(this.h, pt) : pt;
    this.mixHash(ct);
    return ct;
  }
  decryptAndHash(ct: Uint8Array): Uint8Array {
    const pt = this.k ? this.k.decrypt(this.h, ct) : ct;
    this.mixHash(ct);
    return pt;
  }
  split(): [CipherState, CipherState] {
    const [a, b] = hkdf2(this.ck, new Uint8Array(0));
    return [new CipherState(a), new CipherState(b)];
  }
}

function start(rs: Uint8Array): Symmetric {
  const ss = new Symmetric();
  ss.mixHash(enc.encode(NOISE_PROLOGUE));
  ss.mixHash(rs); // <- s (pre-message: responder static)
  return ss;
}

export interface Session {
  send: CipherState;
  recv: CipherState;
  peer: Uint8Array; // peer X25519 static
}

/** Initiator: write message 1. Returns it and a function reading message 2. */
export function initiate(
  s: KeyPair,
  rs: Uint8Array,
  ephemeral: Uint8Array = x25519.utils.randomSecretKey(),
): { msg1: Uint8Array; finish: (msg2: Uint8Array) => Session } {
  const ss = start(rs);
  const e = keyPairFromX(ephemeral);
  // -> e, es, s, ss
  ss.mixHash(e.pub);
  ss.mixKey(dh(e.priv, rs));
  const encS = ss.encryptAndHash(s.pub);
  ss.mixKey(dh(s.priv, rs));
  const payload = ss.encryptAndHash(new Uint8Array(0));
  const msg1 = concat(e.pub, encS, payload);
  return {
    msg1,
    finish(msg2: Uint8Array): Session {
      // <- e, ee, se
      if (msg2.length < 32 + 16) throw new Error("noise: short message 2");
      const re = msg2.subarray(0, 32);
      ss.mixHash(re);
      ss.mixKey(dh(e.priv, re));
      ss.mixKey(dh(s.priv, re));
      ss.decryptAndHash(msg2.subarray(32));
      const [c1, c2] = ss.split();
      return { send: c1, recv: c2, peer: rs };
    },
  };
}

/** Responder (used by tests to check vectors). */
export function respond(
  s: KeyPair,
  msg1: Uint8Array,
  authorize: (peer: Uint8Array) => boolean,
  ephemeral: Uint8Array = x25519.utils.randomSecretKey(),
): { msg2: Uint8Array; session: Session } {
  const ss = start(s.pub);
  const re = msg1.subarray(0, 32);
  ss.mixHash(re);
  ss.mixKey(dh(s.priv, re));
  const rs = ss.decryptAndHash(msg1.subarray(32, 32 + 48));
  ss.mixKey(dh(s.priv, rs));
  ss.decryptAndHash(msg1.subarray(80));
  if (!authorize(rs)) throw new Error("noise: initiator not authorized");
  const e = keyPairFromX(ephemeral);
  ss.mixHash(e.pub);
  ss.mixKey(dh(e.priv, re));
  ss.mixKey(dh(e.priv, rs));
  const payload = ss.encryptAndHash(new Uint8Array(0));
  const [c1, c2] = ss.split();
  return { msg2: concat(e.pub, payload), session: { send: c2, recv: c1, peer: rs } };
}

/** Length-prefixes one Noise message. */
export function frameWire(msg: Uint8Array): Uint8Array<ArrayBuffer> {
  if (msg.length > MAX_NOISE_MSG) throw new Error("noise: message too large");
  const out = new Uint8Array(2 + msg.length);
  new DataView(out.buffer).setUint16(0, msg.length);
  out.set(msg, 2);
  return out;
}

/** Encrypts one frame for the wire. */
export function sealFrame(cs: CipherState, type: number, payload: Uint8Array): Uint8Array<ArrayBuffer> {
  return frameWire(cs.encrypt(new Uint8Array(0), concat(Uint8Array.of(type), payload)));
}

/** Decrypts one Noise transport message into a frame. */
export function openFrame(cs: CipherState, msg: Uint8Array): { type: number; payload: Uint8Array } {
  const pt = cs.decrypt(new Uint8Array(0), msg);
  if (pt.length === 0) throw new Error("noise: empty frame");
  return { type: pt[0], payload: pt.subarray(1) };
}

/** Reassembles length-prefixed messages from arbitrary chunks. */
export class Reassembler {
  private buf: Uint8Array = new Uint8Array(0);
  push(chunk: Uint8Array): Uint8Array[] {
    this.buf = concat(this.buf, chunk);
    const out: Uint8Array[] = [];
    while (this.buf.length >= 2) {
      const n = (this.buf[0] << 8) | this.buf[1];
      if (this.buf.length < 2 + n) break;
      out.push(this.buf.slice(2, 2 + n));
      this.buf = this.buf.subarray(2 + n);
    }
    return out;
  }
}
