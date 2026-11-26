// Checks the TypeScript protocol against the Go vectors
// (go test ./internal/webnoise -update regenerates them).
import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { ed25519 } from "@noble/curves/ed25519.js";
import { equal, fromHex, hex } from "../src/crypto/bytes";
import {
  initiate,
  keyPairFromEd25519,
  openFrame,
  Reassembler,
  respond,
  sealFrame,
  x25519FromEd25519,
} from "../src/crypto/noise";
import { authorizedKey, fingerprint, parseAuthorizedKey } from "../src/crypto/ssh";
import { decodeExecData, decodeExecExit, encodeExit, encodeExecRun, encodeSize, signInMessage } from "../src/proto/webproto";

const v = JSON.parse(readFileSync(new URL("../../../testdata/webproto/vectors.json", import.meta.url), "utf8"));

describe("noise IK", () => {
  const n = v.noise;
  const ik = keyPairFromEd25519(fromHex(n.init_seed));
  const rk = keyPairFromEd25519(fromHex(n.resp_seed));

  it("derives X25519 keys from Ed25519 like Go", () => {
    expect(hex(ik.pub)).toBe(n.init_x25519);
    expect(hex(rk.pub)).toBe(n.resp_x25519);
    expect(hex(ed25519.getPublicKey(fromHex(n.init_seed)))).toBe(n.init_ed25519);
    expect(hex(x25519FromEd25519(fromHex(n.init_ed25519)))).toBe(n.init_x25519);
    expect(hex(x25519FromEd25519(fromHex(n.resp_ed25519)))).toBe(n.resp_x25519);
  });

  it("produces the same handshake and transport bytes", () => {
    const hs = initiate(ik, rk.pub, fromHex(n.init_ephemeral));
    expect(hex(hs.msg1)).toBe(n.msg1);
    const r = respond(rk, hs.msg1, (p) => equal(p, ik.pub), fromHex(n.resp_ephemeral));
    expect(hex(r.msg2)).toBe(n.msg2);
    const init = hs.finish(r.msg2);
    const resp = r.session;
    for (const t of n.transport) {
      const [src, dst] = t.from === "initiator" ? [init, resp] : [resp, init];
      const wire = sealFrame(src.send, t.type, fromHex(t.payload));
      expect(hex(wire)).toBe(t.wire);
      const msgs = new Reassembler().push(wire);
      expect(msgs.length).toBe(1);
      const f = openFrame(dst.recv, msgs[0]);
      expect(f.type).toBe(t.type);
      expect(hex(f.payload)).toBe(t.payload);
    }
  });

  it("fails against the wrong pinned responder key", () => {
    const other = keyPairFromEd25519(fromHex(n.init_ephemeral));
    const hs = initiate(ik, other.pub);
    expect(() => respond(rk, hs.msg1, () => true)).toThrow();
  });

  it("reassembles split and joined messages", () => {
    const r = new Reassembler();
    expect(r.push(Uint8Array.of(0, 3, 1))).toEqual([]);
    const out = r.push(Uint8Array.of(2, 3, 0, 1, 9));
    expect(out.map(hex)).toEqual(["010203", "09"]);
  });
});

describe("sign-in", () => {
  it("signs the same message as Go", () => {
    const s = v.signin;
    const pub = ed25519.getPublicKey(fromHex(s.seed));
    expect(authorizedKey(pub)).toBe(s.key);
    expect(hex(parseAuthorizedKey(s.key))).toBe(hex(pub));
    const msg = signInMessage(fromHex(s.nonce), s.origin, s.host);
    expect(hex(msg)).toBe(s.message);
    expect(hex(ed25519.sign(msg, fromHex(s.seed)))).toBe(s.sig);
    expect(fingerprint(pub)).toBe(s.fingerprint);
  });
});

describe("frames", () => {
  it("encodes like Go", () => {
    expect(hex(encodeSize({ cols: 80, rows: 24 }))).toBe(v.frames.size_80x24);
    expect(hex(encodeExit(0))).toBe(v.frames.exit_0);
    expect(hex(encodeExit(-1))).toBe(v.frames["exit_-1"]);
    expect(hex(encodeExecRun(7, "git status"))).toBe(v.frames.exec_run);
  });

  it("decodes the exec frames Go writes", () => {
    const [id, data] = decodeExecData(fromHex(v.frames.exec_data));
    expect(id).toBe(7);
    expect(new TextDecoder().decode(data)).toBe("hi");
    expect(decodeExecExit(fromHex(v.frames.exec_exit))).toEqual([7, 3]);
  });
});
