---
name: dev
description: >-
  Canonical development loop for tunn.sh (this repo). Use when asked to
  implement, change, fix, or improve tunn.sh: accept the request, decide
  whether it needs a milestone plan, start a worktree, and land the change by
  pull request. Use also when planning a milestone or opening a PR here.
---

# Developing tunn.sh

The loop: **request → (optional milestone) → worktree → pull request.**

## 1. Accept the request

Clarify scope with the user when it is ambiguous; otherwise start. Do not
over-plan a small change.

**No backward compatibility.** Prefer a clean break — rename, remove, replace —
and warn what to redo. Do not add migration paths, dual readers, or "old format
still works" shims unless the user asks. Fold design answers into the repo docs
(plan / BACKLOG), not just chat.

## 2. Milestone — only when it is milestone-sized

For a feature or design that needs alignment, write `docs/PLAN-M<n>.md`
(status · one-liner · why · scope · design · phases · open questions ·
decisions) — `docs/archive/PLAN-M*.md` shows the shape — and treat it as the
first PR or part of the work.

For a **minor, self-contained change** (a fix, a doc), **skip the milestone**
and go straight to a worktree + PR.

## 3. Worktree

Develop **outside** the main checkout (never a repo-local `.worktrees/`).
From the main checkout (`~/Projects/tunn.sh`), the worktree is a sibling at
`../tunn.sh.worktrees/<name>`:

```sh
cd ~/Projects/tunn.sh && git fetch
git worktree add -b <area>/<name> ../tunn.sh.worktrees/<name> master
```

Base on the latest **local** `master` (it can be ahead of `origin` from another
session). Keep `make dev` running from the main checkout and refresh it as work
lands. In a fresh worktree run `npm ci` in `web/app/` before building the app.

## 4. Pull request (the default)

PR-first, always, unless the user explicitly says "commit and deploy" / "merge":

```sh
cd ../tunn.sh.worktrees/<name>        # from the main checkout
git add -A && git commit -m "..."
git push -u origin <branch>
gh pr create --repo wsxiaoys/tunn.sh --base master --title "..." --body "..."
```

Report the PR URL and **stop** — no merge, no push to `master`, no deploy. Keep
the PR body honest about anything unverified.

### Merging (only when told)

`gh pr merge <n> --rebase`. From a worktree its local step errors
(`'master' is already used by worktree …`) but the remote merge already
happened: verify with `gh pr view <n> --json state,mergedAt,mergeCommit`, then
`git push origin --delete <branch>`, fast-forward the main checkout's `master`,
and `git worktree remove --force ../tunn.sh.worktrees/<name>` + `git branch -D <branch>`.

## Repo facts

- Remote `wsxiaoys/tunn.sh`; `gh` is authed as `wsxiaoys`; the history is linear.
- Deploy routing (only when asked): `web/app/` → Cloudflare Pages
  (`npx wrangler pages deploy dist --project-name tunn-app --branch master`);
  `web/site/` is `//go:embed`-ed, so landing edits ship with the relay via
  `fly deploy --app tunn-sh`.
- Do not spin up Docker/colima/VM to reproduce CI; fix defensively and let CI
  verify. A node-protocol change needs the laptop node verified after redeploy.

See `docs/DEPLOY.md` and `docs/BACKLOG.md`.
