import { describe, expect, it } from "vitest";
import { contrast, parseRgb, readable, type Rgb } from "../src/term/contrast";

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
