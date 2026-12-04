import { describe, expect, it } from "vitest";
import { CtrlClient, type CtrlStream } from "../src/net/ctrl";
import { FrameCtrl, FrameData, FramePing, FramePong } from "../src/proto/webproto";

const enc = new TextEncoder();
const dec = new TextDecoder();

class FakeCtrlStream implements CtrlStream {
  onFrame?: (type: number, payload: Uint8Array) => void;
  onClose?: () => void;
  sent: Array<[number, Uint8Array]> = [];
  closed = false;

  writeFrame(type: number, payload: Uint8Array) {
    this.sent.push([type, payload.slice()]);
  }

  close() {
    if (this.closed) return;
    this.closed = true;
    this.onClose?.();
  }

  emit(type: number, payload: Uint8Array) {
    this.onFrame?.(type, payload);
  }
}

describe("CtrlClient", () => {
  it("opens with FrameCtrl and speaks JSON-lines over FrameData", async () => {
    const s = new FakeCtrlStream();
    const c = new CtrlClient(s);
    expect(s.sent.length).toBe(1);
    expect(s.sent[0][0]).toBe(FrameCtrl);
    expect(s.sent[0][1].length).toBe(0);

    const p = c.state();
    expect(s.sent.length).toBe(2);
    expect(s.sent[1][0]).toBe(FrameData);
    expect(dec.decode(s.sent[1][1])).toBe('{"op":"state"}\n');

    // Deliver reply split across two FrameData chunks with a Ping in between.
    s.emit(FrameData, enc.encode('{"cwd":"/tmp",'));
    s.emit(FramePing, new Uint8Array(0));
    s.emit(FrameData, enc.encode('"stats":{"cpu":1,"mem":2,"disk":3}}\n'));

    expect(await p).toEqual({ cwd: "/tmp", stats: { cpu: 1, mem: 2, disk: 3 } });
    expect(s.sent[2][0]).toBe(FramePong);
  });

  it("serializes requests and drops late replies after a timeout", async () => {
    const s = new FakeCtrlStream();
    const c = new CtrlClient(s, 20);

    const p1 = c.state();
    const p2 = c.tabAction("select", { id: "t2" });

    // Only p1 has been sent so far.
    expect(s.sent.length).toBe(2);
    expect(await p1).toBeNull();

    // p2 is now sent.
    expect(s.sent.length).toBe(3);
    expect(JSON.parse(dec.decode(s.sent[2][1]))).toEqual({ op: "tab", action: "select", id: "t2" });

    // Late reply for p1 is dropped; reply for p2 settles p2.
    s.emit(FrameData, enc.encode('{"cwd":"/stale"}\n'));
    s.emit(FrameData, enc.encode('{"cwd":"/fresh"}\n'));
    expect(await p2).toEqual({ cwd: "/fresh" });
  });

  it("resolves pending and future requests with null when closed", async () => {
    const s = new FakeCtrlStream();
    const c = new CtrlClient(s);
    const p = c.state();
    s.close();
    expect(await p).toBeNull();
    expect(await c.state()).toBeNull();
  });
});
