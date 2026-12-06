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

The loop: **request → (optional milestone) → worktree → implement in a
subagent → independent review & QA gate → pull request.**

## 1. Accept the request

Clarify scope with the user when it is ambiguous; otherwise start. Do not
over-plan a small change.

**No backward compatibility.** Prefer a clean break — rename, remove, replace —
and warn what to redo, rather than adding migration paths or dual readers. Fold
design answers into the repo docs (plan / BACKLOG), not just chat.

## 2. Milestone — only when it is milestone-sized

For a feature or design that needs alignment, write `docs/dev/PLAN-M<n>.md`
(status · one-liner · why · scope · design · phases · open questions ·
decisions); `docs/dev/archive/PLAN-M*.md` shows the shape.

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

Run the implementation in a **background subagent**, so the main Pi session
stays interactive: the parent sets the design, answers questions, and reviews,
while the child writes the code. Launch the child against the worktree (`cwd` =
the worktree path) and let it run async; the parent does the review and the PR.

Trivial edits — a doc line, a one-file fix — can be made inline.

## 5. Independent review & QA gate

Before opening (or merging) the PR on any non-trivial change, run two explicit
checks — do not wait for the user to ask:

### Independent review subagent

After implementation and unit tests pass, launch a **separate, fresh subagent**
(not the implementer) against the worktree diff (`git diff master...HEAD`). Ask
it to review critically for correctness, regressions, edge cases, boundary /
dependency leaks, and missing tests. Fix real findings before reporting the PR.
Skip only for trivial doc or one-line edits.

### Cross-stack QA (`qaharness`) decision

Explicitly judge whether the live cross-stack harness (`e2e/qaharness` +
`flutter/test_live/terminal_qa_test.dart`) applies, and record the decision
(pass summary or one-line skip reason) in the PR body:

- **Run it** when the change touches the live end-to-end path: `internal/node`
  (muxers, `sshd`, `session`, `ctrl`, `direct`, `resume`, `agents`),
  `internal/dial`, `cmd/libtunn`, `internal/server` relay/info/watch, or
  Flutter's FFI / SSH / `tunn.ctrl:0` / reconnect / room-watch / SOCKS layers.
- **Skip it** for pure UI/theme/layout work, docs, or isolated refactors with no
  live transport, muxer, or FFI behavior change.

Run it via `make qa` on Linux (supports `QA_MUXERS=hc,rex,herdr,tuios`,
`QA_NETS=clean,slow`, `QA_RACE=1`). On macOS, build `make build dial-lib` and
`go build -o bin/qaharness ./e2e/qaharness`, then run `./bin/qaharness --muxer
<m> --net <n> --tunn-bin ./bin/tunn --workdir ./flutter -- flutter test
test_live/terminal_qa_test.dart` with
`TUNN_DIAL_LIB=$PWD/flutter/macos/Frameworks/libtunn.dylib` (the review subagent
can run this directly).

## 6. Pull request (the default)

PR-first, unless the user explicitly says "commit and deploy" / "merge":

```sh
cd ../tunn.sh.worktrees/<name>
git add -A && git commit -m "..."
git push -u origin <branch>
gh pr create --base master --title "..." --body "..."
```

Report the PR URL and **stop** — no merge, no deploy. Keep the PR body honest
about anything unverified.

### Nothing unpublished

This tree is published as-is, so keep operator-private content out of it: the
deployment platform's name and its config, real machine or user names (fixtures
derive from a neutral host — `dev@Workstation-A.local` → `workstation-a`),
operator values (team ids, host IPs, app domains), and secrets. Deploy and
environment specifics stay operator-local, as the last line of this file says.
Commit messages count too — a message outlives the change.

### Visual checks & screenshots

**Do this proactively — do not wait for the user to ask.** Attach screenshots or
GIFs to the PR, and never commit binaries to the repo.

- **Flutter UI / layout / rendering / scroll changes (required):** render
  before/after offscreen screenshots (e.g. a temporary widget test using
  `matchesGoldenFile` with `--update-goldens`, loading bundled fonts inside
  `tester.runAsync` so text renders cleanly, then removing the temporary test
  file) and embed them in a Before / After table in the PR body before
  reporting the PR.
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

### Merging (only when told)

`gh pr merge <n> --rebase`. From a worktree its local step can error because
`master` is checked out in the main checkout, but the remote merge has already
happened: verify with `gh pr view <n> --json state,mergedAt,mergeCommit`, then
delete the branch, fast-forward the main checkout's `master`, and remove the
worktree.

Deploy and environment specifics are operator-local and intentionally not part of the repo: the public tree carries no production config, no app/region, no runbook. A release *procedure* that names no operator value is fine, and lives as its own skill beside this one — `ios-release` for the iOS client; the values it needs (team id, app record id, key id, issuer, key paths) stay in the operator's own environment, outside the tree.
