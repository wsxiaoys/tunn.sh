// Git reads for the files panel: the command line for one node exec, and
// what `git status --porcelain` prints as records. No DOM, no session.

/** A path as one shell word, for a git invocation. */
export const shellWord = (p: string) => (/^[\w@%+=:,./-]+$/.test(p) ? p : `'${p.replace(/'/g, `'\\''`)}'`);

/** One git command, read-only and never prompting, rooted at a folder. */
export const gitCmd = (root: string, args: string) =>
  `GIT_TERMINAL_PROMPT=0 GIT_PAGER=cat git --no-pager --no-optional-locks --literal-pathspecs -c core.fsmonitor= -C ${shellWord(root)} ${args}`;

/**
 * One exec that reads the repo root and the status together: `rev-parse`
 * prints the root, a NUL, then `git status`. A NUL cannot appear in a path,
 * so it is the one safe separator (stderr is not NUL-delimited).
 */
export const statusCmd = (from: string) =>
  `r=$(${gitCmd(from, "rev-parse --show-toplevel")}) && printf '%s\\0' "$r" && ${gitCmd(from, "status --porcelain=v1 -z -b")}`;

/** The combined exec's answer: the repo root, then the porcelain status. */
export function parseStatus(out: string): { repo: string; status: string } | null {
  const nul = out.indexOf("\0");
  if (nul < 0) return null;
  return { repo: out.slice(0, nul), status: out.slice(nul + 1) };
}

export interface Change {
  /** git's index (X) and work-tree (Y) status letters. */
  x: string;
  y: string;
  path: string;
  /** The original path of a rename or a copy. */
  from?: string;
}

/** What `git status -b` says about the checked-out branch. */
export interface Branch {
  name: string;
  upstream?: string;
  ahead: number;
  behind: number;
  detached: boolean;
  /** A repository with no commit yet. */
  unborn: boolean;
}

/** Where a change sits: in the index, in the work tree, or not tracked at all. */
export type Group = "staged" | "changes" | "untracked";

export const GROUPS: { key: Group; label: string }[] = [
  { key: "staged", label: "Staged" },
  { key: "changes", label: "Changes" },
  { key: "untracked", label: "Untracked" },
];

/** A repository larger than this answers with its first slice. */
export const MAX_CHANGES = 2000;

/** A word for a change's letter. */
export const MARK_WORD: Record<string, string> = {
  A: "added", D: "deleted", M: "modified", R: "renamed", C: "copied", T: "type changed", U: "conflict", "?": "untracked",
};

/** `git status --porcelain=v1 -z` as records; nothing is quoted, so names are verbatim. */
export function parseChanges(z: string): Change[] {
  const out: Change[] = [];
  const parts = z.split("\0");
  for (let i = 0; i < parts.length && out.length < MAX_CHANGES; i++) {
    const rec = parts[i];
    if (!rec || rec.startsWith("##")) continue;
    const x = rec[0] ?? "";
    const y = rec[1] ?? "";
    const path = rec.slice(3);
    // A rename or copy is `XY path` then the original path; every other is one record.
    const from = x === "R" || x === "C" ? parts[++i] ?? "" : undefined;
    out.push(from === undefined ? { x, y, path } : { x, y, path, from });
  }
  return out;
}

/** git's letter for a change, one per row. */
export function mark(c: Change): string {
  if (c.x === "?" && c.y === "?") return "?";
  if (c.x === "U" || c.y === "U" || (c.x === "A" && c.y === "A") || (c.x === "D" && c.y === "D")) return "U";
  for (const ch of [c.x, c.y]) {
    if (ch === "D" || ch === "R" || ch === "C" || ch === "A" || ch === "T") return ch;
  }
  return "M";
}

/**
 * The `##` header `git status -b -z` prints first. `git status` prints paths
 * relative to the repository root and the header alongside them, so one call
 * answers both the branch and the list.
 */
export function parseBranch(z: string): Branch | null {
  const rec = z.split("\0").find((r) => r.startsWith("## "));
  if (!rec) return null;
  let name = rec.slice(3);
  let unborn = false;
  if (name.startsWith("No commits yet on ")) {
    name = name.slice("No commits yet on ".length);
    unborn = true;
  }
  if (name === "HEAD (no branch)") return { name: "HEAD", ahead: 0, behind: 0, detached: true, unborn };
  let upstream: string | undefined;
  let ahead = 0;
  let behind = 0;
  const dots = name.indexOf("...");
  if (dots >= 0) {
    const rest = name.slice(dots + 3);
    name = name.slice(0, dots);
    const bracket = rest.indexOf(" [");
    upstream = bracket >= 0 ? rest.slice(0, bracket) : rest;
    const tail = rest.slice(bracket);
    const a = /ahead (\d+)/.exec(tail);
    const b = /behind (\d+)/.exec(tail);
    ahead = a ? Number(a[1]) : 0;
    behind = b ? Number(b[1]) : 0;
  }
  return { name, upstream, ahead, behind, detached: false, unborn };
}

/** Where a change sits, so the list can read in sections. */
export function groupOf(c: Change): Group {
  if (c.x === "?" && c.y === "?") return "untracked";
  if (c.y !== " " && c.y !== "?") return "changes";
  return "staged";
}

/** Changes as the non-empty sections to show, in a fixed order. */
export function groupChanges(list: Change[]): { label: string; items: Change[] }[] {
  return GROUPS.map((g) => ({ label: g.label, items: list.filter((c) => groupOf(c) === g.key) })).filter((s) => s.items.length > 0);
}
