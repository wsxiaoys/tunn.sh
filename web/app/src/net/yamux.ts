// Spike (proto/yamux-js): nest one yamux session inside one tunn.sh Noise web
// session. The Noise transport is message-framed (2-byte length + 1 type byte,
// see crypto/noise.ts); yamux wants a duplex byte stream, so this adapter
// carries yamux bytes in FrameData frames — the mirror of internal/webproto's
// ByteStream, which does the same on the node side.
//
// Every web session is muxed: serveWeb reads the first frame, requires
// FrameMux, and runs yamux.Server over a ByteStream; this class is the browser
// half.
import { createClient, type Session as YamuxSession } from "@stateforward/yamux.ts";
import {
  type CipherState,
  frameWire,
  initiate,
  keyPairFromEd25519,
  openFrame,
  Reassembler,
  type Session as NoiseSession,
  sealFrame,
  x25519FromEd25519,
} from "../crypto/noise";
import { parseAuthorizedKey } from "../crypto/ssh";
import { FrameData, FrameMux, FramePing, FramePong, MAX_DATA } from "../proto/webproto";

const EMPTY = new Uint8Array(0);

/** Sends one already-sealed Noise wire message (2-byte length + ciphertext). */
export type SendWire = (wire: Uint8Array<ArrayBuffer>) => void;

export class NoiseMux {
  /** The nested yamux client session, riding inside the Noise session. */
  readonly session: YamuxSession;
  private readonly hs: ReturnType<typeof initiate>;
  private noiseSend?: CipherState;
  private noiseRecv?: CipherState;
  private readonly rx = new Reassembler();
  private ctrl: ReadableStreamDefaultController<Uint8Array> | null = null;
  private resolveReady!: () => void;
  /** Resolves once the Noise handshake finished and FrameMux was sent. */
  readonly ready: Promise<void>;
  private done = false;

  constructor(deviceSeed: Uint8Array, hostKeyLine: string, private readonly send: SendWire) {
    const rs = x25519FromEd25519(parseAuthorizedKey(hostKeyLine));
    const s = keyPairFromEd25519(deviceSeed);
    this.hs = initiate(s, rs);
    this.ready = new Promise<void>((r) => (this.resolveReady = r));

    const readable = new ReadableStream<Uint8Array>({
      start: (c) => {
        this.ctrl = c;
      },
      cancel: () => {
        this.done = true;
      },
    });
    const writable = new WritableStream<Uint8Array>({
      write: (chunk) => this.writeBytes(chunk),
    });
    this.session = createClient({ readable, writable });
    this.send(frameWire(this.hs.msg1)); // Noise message 1 goes first
  }

  /** Feeds one Noise wire message received from the node. */
  feed(wire: Uint8Array) {
    if (this.done) return;
    for (const msg of this.rx.push(wire)) {
      if (!this.noiseRecv) {
        const s: NoiseSession = this.hs.finish(msg);
        this.noiseSend = s.send;
        this.noiseRecv = s.recv;
        this.send(sealFrame(this.noiseSend, FrameMux, EMPTY)); // select the mux on the node
        this.resolveReady();
        continue;
      }
      const f = openFrame(this.noiseRecv, msg);
      if (f.type === FrameData) this.ctrl?.enqueue(f.payload);
      else if (f.type === FramePing) this.send(sealFrame(this.noiseSend!, FramePong, EMPTY));
    }
  }

  /** Ends the readable side so yamux sees the transport close. */
  close() {
    if (this.done) return;
    this.done = true;
    try {
      this.ctrl?.close();
    } catch {
      /* already closed */
    }
  }

  private writeBytes(chunk: Uint8Array) {
    if (!this.noiseSend) throw new Error("yamux wrote before the Noise handshake finished");
    for (let i = 0; i < chunk.length; i += MAX_DATA) {
      this.send(sealFrame(this.noiseSend, FrameData, chunk.subarray(i, i + MAX_DATA)));
    }
  }
}
