import { describe, expect, it } from "vitest";

import { gitCmd, groupChanges, groupOf, mark, parseBranch, parseChanges, parseStatus, shellWord, statusCmd } from "../src/views/changes";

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

describe("statusCmd", () => {
  it("folds rev-parse and status into one exec, NUL-separated", () => {
    const c = statusCmd("/a b");
    expect(c).toContain("rev-parse --show-toplevel");
    expect(c).toContain("status --porcelain=v1 -z -b");
    expect(c).toContain("printf '%s\\0'");
    expect(c.match(/ -C /g)).toHaveLength(2); // both reads run from the folder
  });
});

describe("parseStatus", () => {
  it("splits the root from the porcelain status at the first NUL", () => {
    expect(parseStatus("/repo\0## main\0 M a\0")).toEqual({ repo: "/repo", status: "## main\0 M a\0" });
  });

  it("is null when rev-parse failed and nothing was NUL-terminated", () => {
    expect(parseStatus("fatal: not a git repository (or any parent): .git\n")).toBeNull();
  });
});

describe("parseBranch", () => {
  it("reads a tracking branch with ahead/behind", () => {
    expect(parseBranch("## main...origin/main [ahead 2, behind 1]\0 M a\0")).toEqual({
      name: "main",
      upstream: "origin/main",
      ahead: 2,
      behind: 1,
      detached: false,
      unborn: false,
    });
  });

  it("reads a lone branch, an upstream with no counts, and a gone upstream", () => {
    expect(parseBranch("## work\0")).toEqual({ name: "work", upstream: undefined, ahead: 0, behind: 0, detached: false, unborn: false });
    expect(parseBranch("## main...origin/main\0")).toMatchObject({ name: "main", upstream: "origin/main", ahead: 0, behind: 0 });
    expect(parseBranch("## main...origin/main [gone]\0")).toMatchObject({ name: "main", upstream: "origin/main" });
  });

  it("reads a detached HEAD and an unborn branch", () => {
    expect(parseBranch("## HEAD (no branch)\0")).toMatchObject({ name: "HEAD", detached: true });
    expect(parseBranch("## No commits yet on main\0")).toMatchObject({ name: "main", unborn: true });
  });

  it("is null without a header", () => {
    expect(parseBranch(" M a\0")).toBeNull();
  });
});

describe("groupChanges", () => {
  it("splits staged, work-tree and untracked, dropping empty sections", () => {
    const list = [
      { x: "A", y: " ", path: "a" },
      { x: " ", y: "M", path: "b" },
      { x: "?", y: "?", path: "c" },
    ];
    expect(groupChanges(list).map((s) => [s.label, s.items.map((i) => i.path)])).toEqual([
      ["Staged", ["a"]],
      ["Changes", ["b"]],
      ["Untracked", ["c"]],
    ]);
    expect(groupChanges([{ x: " ", y: "M", path: "b" }]).map((s) => s.label)).toEqual(["Changes"]);
  });

  it("keeps a change that is both staged and modified in the work tree", () => {
    expect(groupOf({ x: "M", y: "M", path: "a" })).toBe("changes");
  });
});
