---
name: dev
description: >-
  Canonical development loop for tunn.sh (this repo). Use when asked to
  implement, change, fix, or improve tunn.sh: accept the request, decide
  whether it needs a milestone plan, start a worktree, implement and
  independently review (including a qaharness QA check when applicable), and
  land the change by pull request. Use also when planning a milestone or
  opening a PR here.
---

# Developing tunn.sh

The loop: **request → (optional milestone) → worktree → [implement subagent +
visual checks → rebase & resolve conflicts → open/update PR → independent review
subagent] until clean + QA gate → report PR.**

## 1. Accept the request

Clarify scope with the user when it is ambiguous; otherwise start. Do not
over-plan a small change.

**No backward compatibility.** Prefer a clean break — rename, remove, replace —
and warn what to redo, rather than adding migration paths or dual readers. Fold
design answers into the repo docs / plan, not just chat.

## 2. Milestone — only when it is milestone-sized

For a feature or design that needs alignment, write `docs/dev/PLAN-<name>.md`
(status · one-liner · why · scope · design · phases · open questions ·
decisions), and remove it once shipped (git history keeps the record).

For a **minor, self-contained change**, skip the milestone and go straight to a
worktree + PR.

## 3. Worktree

Develop **outside** the main checkout (never a repo-local `.worktrees/`). From
the main checkout, create a sibling worktree:

```sh
git fetch
git worktree add -b <area>/<name> ../tunn.sh.worktrees/<name> master
```

Base on the latest **local** `master` (it can be ahead of `origin`).

## 4. Implement in a subagent

Run the implementation in a **background subagent**, so the main session
stays interactive: the parent sets the design, answers questions, and reviews,
while the child writes the code. Launch the child against the worktree (`cwd` =
the worktree path) and let it run async; the parent does the review and the PR.
Check relevant references when applicable:
[`references/paired-paths.md`](references/paired-paths.md),
[`references/flutter.md`](references/flutter.md).

Trivial edits — a doc line, a one-file fix — can be made inline.

## 5. Rebase, visual checks & open pull request (the default)

PR-first, unless the user explicitly says "commit and deploy" / "merge".
Before opening or updating the PR for review, **rebase onto the latest `master`
and resolve any conflicts first** (then re-run tests) so review never starts on
a stale or conflicted branch. Prepare visual evidence (when applicable) and
**open the PR before launching the independent review subagent**, so the
reviewer can inspect the entire PR — code diff, PR description, and before/after
screenshots — together:

```sh
cd ../tunn.sh.worktrees/<name>
git add -A && git commit -m "..."
git fetch && git rebase origin/master   # use local master if ahead; resolve conflicts & re-test
git push -u --force-with-lease origin <branch>
gh pr create --draft --base master --title "..." --body "..."
```

Run `go run ./scripts/checkratchets` (or `make ratchets`) before opening a PR
to check the `wallclock_sleep` and `exec_no_ctx` ratchets and any `sunset`
expiry markers (also enforced by the PR `lint` job). Run
`go run ./scripts/checkratchets -tighten` (or `make ratchets-tighten`) only in
dedicated deflake/cleanup PRs so parallel feature PRs do not conflict on
`scripts/checkratchets/ratchets.json`.

Keep the PR body honest about anything unverified. Do **not** report the PR as
ready or merge until Step 6 passes clean.

**Open the PR as a draft and keep it draft until review has passed.** Every PR
stays `--draft` while the review gate runs; flip it ready with `gh pr ready <n>`
once the review verdict is clean (or immediately when review is skipped — e.g.
trivial edits or mock UI PRs), before reporting the PR to the user. Never mark a
draft ready just to signal "implementation done" — the flip to ready is the
signal that review is finished.

### Nothing unpublished

This tree is published as-is, so keep operator-private content out of it: the
deployment platform's name and its config, real machine or user names (fixtures
derive from a neutral host — `dev@Workstation-A.local` → `workstation-a`),
operator values (team ids, host IPs, app domains), and secrets. Deploy and
environment specifics stay operator-local, as the last line of this file says.
Commit messages count too — a message outlives the change.

### Visual checks & screenshots

**Do this proactively before review — do not wait for the user to ask.** Attach
screenshots or GIFs to the PR so both the independent review subagent and the
user can inspect them, and never commit binaries to the repo.

- **Flutter UI / layout / rendering / scroll changes (required):** render
  before/after offscreen screenshots (e.g. a temporary widget test using
  `matchesGoldenFile` with `--update-goldens`, loading bundled fonts inside
  `tester.runAsync` so text renders cleanly, then removing the temporary test
  file) and embed them in a Before / After table in the PR body **before**
  handing the PR to the review subagent.
- **Web UI / layout / styling changes (`cmd/tunn/webui/`, `web/`) (required):**
  capture before/after PNG screenshots using a headless browser (e.g. headless
  Chrome/Chromium or Playwright) rendered with deterministic, neutral
  mock/fixture data (strictly following `### Nothing unpublished` — no real
  hostnames, rooms, IPs, or operator values). Cover the affected viewport(s)
  (e.g. desktop `1280×800`, plus mobile `375×812` whenever responsive layout is
  affected). Remove any temporary capture scripts/artifacts and
  untracked/rebuilt `dist/` assets before committing (never commit binaries or
  build artifacts), host the PNGs via the secret GitHub Gist flow below, and
  embed them in a Before / After table in the PR body **before** handing the PR
  to the review subagent.
- **TUI / CLI user-visible flows (optional):** run the real thing by hand and
  record a short **GIF** so reviewers can watch it too. Drive a throwaway local
  relay with throwaway keys — never a real room or key:

```sh
scripts/rec-tmux.sh <session> /tmp/demo.cast         # record an attached tmux session
scripts/cast-to-gif.sh /tmp/demo.cast /tmp/demo.gif  # asciicast → GIF
```

Give each actor (relay, admin TUI, joining node) its own tmux pane, then detach
the client to finish. Keep it small (≲1–2 MB); `agg` already trims idle time.

Prefer hosting binaries in a **secret (private) GitHub Gist** rather than
third-party image hosts — secret gist raw URLs are unguessable yet render inline
through GitHub's image proxy (camo):

```sh
# 1. Create a secret gist (gh gist create is secret by default; file must be non-empty)
printf 'PR #<n> screenshots\n' > /tmp/gist-readme.md
GIST_URL=$(gh gist create -d "PR #<n> screenshots" /tmp/gist-readme.md)
GIST_ID=${GIST_URL##*/}

# 2. Clone the gist repo, commit the PNG/GIF files, and push
git clone "https://gist.github.com/${GIST_ID}.git" "/tmp/gist-${GIST_ID}"
cp /tmp/before.png /tmp/after.png "/tmp/gist-${GIST_ID}/"
git -C "/tmp/gist-${GIST_ID}" add before.png after.png
git -C "/tmp/gist-${GIST_ID}" commit -m "Add PR screenshots"
git -C "/tmp/gist-${GIST_ID}" push
SHA=$(git -C "/tmp/gist-${GIST_ID}" rev-parse HEAD)
```

Embed each file in the PR body as
`![after](https://gist.githubusercontent.com/<user>/<gist-id>/raw/<sha>/after.png)`.

## 6. Independent review & QA gate (loop until clean)

On any non-trivial change, run two explicit checks against the opened PR before
reporting it ready (or merging) — do not wait for the user to ask:

### Independent review subagent

**Rebase onto the latest `master` and resolve all merge conflicts before
starting review** — never send a conflicted or stale branch straight to review.
After rebasing cleanly, unit tests pass, visual screenshots are captured (when
applicable), and the PR is open and conflict-free, launch a **separate, fresh
subagent** (not the implementer) and hand it the **entire PR** (PR number/URL,
worktree diff `git diff origin/master...HEAD`, and before/after screenshot
paths/links). Ask it to review critically for correctness, regressions, visual
issues, edge cases, boundary / dependency leaks, and missing tests.

**Treat `implement/fix → rebase & resolve conflicts → update PR & screenshots → review subagent` as a loop:**
if the review finds real code or visual issues, fix them (via the implementer or
inline for small tweaks), rebase onto `master` again if it has moved, re-run
tests, refresh the PR (and before/after screenshots if visuals changed), and run
another independent review pass. Repeat until the review comes back clean with
no blocking findings — never report the PR ready or merge with unresolved review
issues. Skip for trivial doc/one-line edits and mock UI PRs (for mock UI PRs,
still attach before/after screenshots, then flip ready right away without
running the review subagent).

**Review references** — check [`references/paired-paths.md`](references/paired-paths.md) when touching one side of a paired path, and [`references/flutter.md`](references/flutter.md) when touching `flutter/`.

### Cross-stack QA (`qaharness`) decision

Explicitly judge whether `e2e/tools/qaharness` applies, and record the decision (pass
summary or one-line skip reason) in the PR body:

- **Run it** when the change touches the live end-to-end path: `internal/muxer`,
  `internal/node` (`sshd`, `session`, `ctrl`, `agents`), `internal/x/link/dial`,
  `internal/x/link/listener`, `internal/device/{cli,relayssh,ping}`,
  `cmd/libtunn`, `internal/server` relay/info/watch, or client transport /
  reconnect / control-channel layers.
- **Skip it** for pure UI/layout work, docs, or isolated refactors with no live
  transport, muxer, or end-to-end behavior change.

Run it via `make qa` (supports `QA_MUXERS=hc,rex,herdr,tuios`,
`QA_NETS=clean,slow`, `QA_RACE=1`) or `bin/qaharness` directly; the review
subagent can run it as part of its pass.

Once the review loop and QA gate are clean, flip the PR from draft to ready
(`gh pr ready <n>`, confirming `gh pr view <n> --json isDraft` is `false`),
report the PR URL, and **stop** — no merge, no deploy.

### Merging (only when told)

Confirm the PR is no longer a draft (`gh pr ready <n>` if still draft), then run
`gh pr merge <n> --squash`. From a worktree its local step can error because
`master` is checked out in the main checkout, but the remote merge has already
happened: verify with `gh pr view <n> --json state,mergedAt,mergeCommit`, then
delete the branch, fast-forward the main checkout's `master`, and remove the
worktree.

Deploy and environment specifics are operator-local and intentionally not part of the repo: the public tree carries no production config, no app/region, no runbook. A release *procedure* that names no operator value is fine, and lives as its own skill beside this one — `ios-release` for the iOS client; the values it needs (team id, app record id, key id, issuer, key paths) stay in the operator's own environment, outside the tree.
