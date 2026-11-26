// Git reads for the files panel: the command line for one node exec, and
// what `git status --porcelain` prints as records. No DOM, no session.

/** A path as one shell word, for a git invocation. */
export const shellWord = (p: string) => (/^[\w@%+=:,./-]+$/.test(p) ? p : `'${p.replace(/'/g, `'\\''`)}'`);

/** One git command, read-only and never prompting, rooted at a folder. */
export const gitCmd = (root: string, args: string) =>
  `GIT_TERMINAL_PROMPT=0 GIT_PAGER=cat git --no-pager --no-optional-locks --literal-pathspecs -c core.fsmonitor= -C ${shellWord(root)} ${args}`;

export interface Change {
  /** git's index (X) and work-tree (Y) status letters. */
  x: string;
  y: string;
  path: string;
  /** The original path of a rename or a copy. */
  from?: string;
}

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
