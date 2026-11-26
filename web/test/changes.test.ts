import { describe, expect, it } from "vitest";

import { gitCmd, mark, parseChanges, shellWord } from "../src/views/changes";

describe("parseChanges", () => {
  it("reads porcelain -z records, including rename pairs", () => {
    const z = " D del.txt\0 M mod.txt\0R  new.txt\0old.txt\0?? untracked.txt\0";
    expect(parseChanges(z)).toEqual([
      { x: " ", y: "D", path: "del.txt" },
      { x: " ", y: "M", path: "mod.txt" },
      { x: "R", y: " ", path: "new.txt", from: "old.txt" },
      { x: "?", y: "?", path: "untracked.txt" },
    ]);
  });

  it("skips a branch header and empty records", () => {
    expect(parseChanges("## main\0\0")).toEqual([]);
  });
});

describe("mark", () => {
  it("takes git's letter", () => {
    expect(mark({ x: "A", y: " ", path: "" })).toBe("A");
    expect(mark({ x: " ", y: "D", path: "" })).toBe("D");
    expect(mark({ x: "R", y: " ", path: "" })).toBe("R");
    expect(mark({ x: "?", y: "?", path: "" })).toBe("?");
    expect(mark({ x: "U", y: "U", path: "" })).toBe("U");
    expect(mark({ x: " ", y: "M", path: "" })).toBe("M");
  });
});

describe("gitCmd", () => {
  it("quotes a folder and never prompts", () => {
    expect(gitCmd("/a b", "status")).toContain("-C '/a b' status");
    expect(gitCmd("/a b", "status")).toContain("GIT_TERMINAL_PROMPT=0");
    expect(shellWord("plain")).toBe("plain");
    expect(shellWord("a'b")).toBe("'a'\\''b'");
  });
});
