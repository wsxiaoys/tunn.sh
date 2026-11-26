// The browser half of the mux frame codec: MuxStream frames webproto frames
// on a yamux stream (a 2-byte length, the type byte, the payload) and reads
// them back across arbitrary chunk boundaries. A fake yamux stream stands in
// for the session so the codec is tested on its own.
import { describe, expect, it } from "vitest";
import type { Stream as YamuxStream } from "@stateforward/yamux.ts";
import { MuxStream } from "../src/net/mux";
import { FrameData, FrameOpen, FramePing } from "../src/proto/webproto";

class FakeStream {
  readable: ReadableStream<Uint8Array>;
  writable: WritableStream<Uint8Array>;
  written: Uint8Array[] = [];
  resets = 0;
  private ctrl!: ReadableStreamDefaultController<Uint8Array>;

  constructor() {
    this.readable = new ReadableStream({ start: (c) => (this.ctrl = c) });
    this.writable = new WritableStream({
      write: (chunk) => {
        this.written.push(chunk);
      },
    });
  }

  feed(b: Uint8Array) {
    this.ctrl.enqueue(b);
  }

  reset() {
    this.resets++;
    return Promise.resolve();
  }
}

const tick = () => new Promise((r) => setTimeout(r, 0));
const wrap = (f: FakeStream) => new MuxStream(f as unknown as YamuxStream);

describe("MuxStream", () => {
  it("frames a write as length + type + payload", async () => {
    const f = new FakeStream();
    const s = wrap(f);
    s.writeFrame(FrameOpen, new Uint8Array([1, 2, 3]));
    await tick();
    expect(Array.from(f.written[0])).toEqual([0, 4, FrameOpen, 1, 2, 3]);
  });

  it("reassembles frames split across chunks, in order", async () => {
    const f = new FakeStream();
    const s = wrap(f);
    const got: Array<[number, number[]]> = [];
    s.onFrame = (type, payload) => got.push([type, Array.from(payload)]);

    // Two frames, fed one byte at a time:  [Ping] [Data "hi"]
    const wire = new Uint8Array([0, 1, FramePing, 0, 3, FrameData, 0x68, 0x69]);
    for (const b of wire) f.feed(Uint8Array.of(b));
    await tick();
    await tick();
    expect(got).toEqual([
      [FramePing, []],
      [FrameData, [0x68, 0x69]],
    ]);
  });

  it("counts queued bytes and closes with a reset", async () => {
    const f = new FakeStream();
    const s = wrap(f);
    s.writeFrame(FrameData, new Uint8Array(10));
    expect(s.buffered).toBe(13); // 2 length + 1 type + 10
    await tick();
    expect(s.buffered).toBe(0);

    let closed = 0;
    s.onClose = () => closed++;
    s.close();
    expect(f.resets).toBe(1);
    expect(closed).toBe(1);
    s.close(); // idempotent
    expect(f.resets).toBe(1);
  });
});
