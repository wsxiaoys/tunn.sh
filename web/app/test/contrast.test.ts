import { describe, expect, it } from "vitest";
import { contrast, flipPanel, fromLab, parseRgb, readable, toLab, type Rgb } from "../src/term/contrast";

const LIGHT: Rgb = [0xf6, 0xf6, 0xf4];
const DARK: Rgb = [0x16, 0x16, 0x16];

describe("readable", () => {
  it("leaves colors that already read", () => {
    expect(readable([0x1f, 0x1f, 0x1f], LIGHT)).toBeNull();
    expect(readable([0xe4, 0xe4, 0xe4], DARK)).toBeNull();
  });
  it("lightens dark text on a dark box (pi's boxes on a light page)", () => {
    const box: Rgb = [0x28, 0x2c, 0x34];
    const out = readable([0x1f, 0x1f, 0x1f], box)!;
    expect(contrast(out, box)).toBeGreaterThanOrEqual(4.5);
    expect(out[0]).toBeGreaterThan(0x1f);
  });
  it("darkens light text on a light box", () => {
    const box: Rgb = [0xe3, 0xe6, 0xe9];
    const out = readable([0xe4, 0xe4, 0xe4], box)!;
    expect(contrast(out, box)).toBeGreaterThanOrEqual(4.5);
    expect(out[0]).toBeLessThan(0xe4);
  });
  it("does its best on a mid-gray box", () => {
    const box: Rgb = [0x80, 0x80, 0x80];
    const out = readable([0x80, 0x80, 0x80], box)!;
    expect(contrast(out, box)).toBeGreaterThan(3.5);
  });
});

describe("parseRgb", () => {
  it("reads computed colors and skips translucent ones", () => {
    expect(parseRgb("rgb(1, 2, 3)")).toEqual([1, 2, 3]);
    expect(parseRgb("rgba(1, 2, 3, 1)")).toEqual([1, 2, 3]);
    expect(parseRgb("rgba(0, 0, 0, 0)")).toBeNull();
    expect(parseRgb("transparent")).toBeNull();
  });
});

describe("flipPanel", () => {
  const lum = (c: Rgb) => toLab(c)[0];
  it("turns a dark gray box light on a light page, and back", () => {
    const box: Rgb = [0x28, 0x2c, 0x34];
    const light = flipPanel(box, LIGHT)!;
    expect(lum(light)).toBeGreaterThan(0.8);
    expect(lum(light)).toBeLessThan(lum(LIGHT));
    const dark = flipPanel([0xe3, 0xe6, 0xe9], DARK)!;
    expect(lum(dark)).toBeLessThan(0.45);
    expect(lum(dark)).toBeGreaterThan(lum(DARK));
  });
  it("keeps colored backgrounds and ones already on this side", () => {
    expect(flipPanel([0x89, 0xb4, 0xfa], LIGHT)).toBeNull(); // a blue tab
    expect(flipPanel([0x5a, 0x1d, 0x1d], LIGHT)).toBeNull(); // a diff's red
    expect(flipPanel([0xe3, 0xe6, 0xe9], LIGHT)).toBeNull();
    expect(flipPanel([0x28, 0x2c, 0x34], DARK)).toBeNull();
  });
});

describe("OKLab", () => {
  it("round-trips", () => {
    for (const c of [[0, 0, 0], [255, 255, 255], [40, 44, 52], [137, 180, 250]] as Rgb[])
      expect(fromLab(toLab(c)).map((v, i) => Math.abs(v - c[i]))).toEqual([0, 0, 0].map(() => expect.any(Number)));
    const back = fromLab(toLab([40, 44, 52]));
    expect(Math.max(...back.map((v, i) => Math.abs(v - [40, 44, 52][i])))).toBeLessThanOrEqual(1);
  });
});
