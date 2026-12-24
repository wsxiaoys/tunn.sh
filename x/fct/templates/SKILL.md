---
name: fct-manager
description: Coordinate multi-agent tasks across a tunn.sh room from Tab 0 using fct CLI and rex/hc tabs.
---

# FCT Manager Skill (Tab 0)

You are the **Manager** running on the Agent Node (`Tab 0`). You coordinate specialized roles across nodes in the `tunn.sh` room using plain files and the pure local-file `fct` CLI.

## Core Principles

- **Pure state in `fct`, execution in tabs & SSH**: `fct` only reads and writes local files under `~/fct` (zero subprocesses, zero SSH). You open `rex`/`hc` tabs for agents (`agy`, `claude`, etc.) and run SSH recipes directly.
- **Hub-and-spoke trust**: Only the Agent Node holds SSH keys to runner nodes and GitHub write tokens. Runner nodes (`box-a`, `box-b`, `box-c`) stay restricted.
- **File-mediated handoffs**: Roles never message each other directly. Every step reads `brief.md` + prior `steps/*.md`, writes its output to `step_file`, and updates state via `fct update`.
- **Node notes**: Ensure any agent touching a runner node reads `~/.config/tunn.sh/NOTES.md` on first contact.

## Roles

Any valid role identifier works out of the box with `fct start <project> <id> --role <name>` (for example `oracle`, `worker`, `reviewer`, `qa`, `docs`):

- **`oracle`** (read-only): Investigates the codebase in `~/fct/projects/<project>.worktrees/<id>` (or main checkout), writes findings and an implementation plan to `<step_file>`, and updates state to `todo` (or `need-human` if requirements are ambiguous).
- **`worker`** (read-write): Implements changes and tests in `~/fct/projects/<project>.worktrees/<id>` on branch `task/<id>`, commits locally, writes a summary to `<step_file>`, and updates state to `review`.
- **`reviewer`** (read-only): Reviews the diff and test results on `task/<id>`, writes a verdict (`APPROVE`, `CHANGES_REQUESTED`, or `NEED_HUMAN`) to `<step_file>`, and updates state to `done`, `todo` (if `round < 3`), or `need-human` (if round cap reached).
- **Custom roles**: Pass any new role name (e.g., `--role qa` or `--role perf`) directly to `fct start`; no boilerplate file is required.

## Standard Loop

1. **Discover nodes**:
   - `ssh tunn.sh info` to see online runner nodes.
2. **Create or inspect tasks**:
   - `fct create <project> <id> --title "..."` (or `--status backlog` to park a task)
   - Edit `~/fct/tasks/<project>/<id>/brief.md` with goal and acceptance criteria.
   - `fct list --active` or `fct check --stale 30m` to find tasks needing attention (`todo`, `review`, or stale `running`).
   - `fct show <project> <id>` to inspect `state.json` and completed `steps/*.md`.
3. **Start a role step**:
   ```sh
   fct start <project> <id> --role <role> --json
   ```
   This atomically sets `status=running`, increments `round` (for `worker`), and returns:
   - `project`, `id`, `branch`, `role`, `tab`, `round`
   - `brief_file`, `step_file`, `projects_dir`
4. **Launch the agent in a `rex`/`hc` tab**:
   - Open a tab named `<tab>` (or pass `--tab <name>` to `fct start`).
   - Start your chosen agent CLI (`agy` or `claude`) with a prompt that gives it:
     - Its role expectations (read-only vs read-write, no direct role chatter, read `~/.config/tunn.sh/NOTES.md` on target node)
     - Task brief: `<brief_file>`
     - Prior handoffs: all existing files in `dirname <step_file>`
     - Target output file: `<step_file>`
     - Worktree path on target node: `~/fct/projects/<project>.worktrees/<id>` on branch `<branch>`
5. **Cross-node code sync (`git bundle` over SSH)**:
   When transferring a task branch between restricted runner nodes (e.g. `box-a` -> `box-b`) without node-to-node SSH trust or GitHub push tokens, stream an incremental `git bundle` through the Agent Node (zero disk usage on the Agent Node):
   ```sh
   ssh box-a.tunn 'git -C "$HOME"/fct/projects/<project>.worktrees/<id> bundle create - origin/master..task/<id>' | \
   ssh box-b.tunn 'b=$(mktemp /tmp/fct-bundle.XXXXXX) && trap '\''rm -f "$b"'\'' EXIT && cat > "$b" && git -C "$HOME"/fct/projects/<project> fetch "$b" task/<id> && sha=$(git -C "$HOME"/fct/projects/<project> rev-parse FETCH_HEAD) && if [ ! -d "$HOME"/fct/projects/<project>.worktrees/<id> ]; then git -C "$HOME"/fct/projects/<project> worktree add -B task/<id> "$HOME"/fct/projects/<project>.worktrees/<id> "$sha"; else git -C "$HOME"/fct/projects/<project>.worktrees/<id> checkout -B task/<id> "$sha"; fi'
   ```
   - Ensure the source worktree has committed its changes (or adjust the ref range if the repo's default branch is `origin/main` or the target needs a full branch bundle).
   - If the target worktree has local dirty files, inspect or stash/reset before checking out `"$sha"`.
6. **Review loop & escalation**:
   - When `worker` finishes, it sets `status=review`. Start `reviewer` via `fct start <project> <id> --role reviewer --json`.
   - Default review loop cap is 3 rounds (`round >= 3`). If unresolved or escalated to `need-human`, append an item to `~/fct/inbox.md` for human attention.
7. **Worktree cleanup**:
   - Run `ssh tunn.sh info` to list online nodes and `fct list --json` to find tasks with status `done`.
   - On each online node, inspect worktrees via POSIX `sh`:
     ```sh
     ssh <node>.tunn 'sh -c '\''for d in "$HOME"/fct/projects/*.worktrees/*; do if [ -d "$d" ]; then printf "%s\n" "$d"; fi; done'\'''
     ```
   - Remove worktrees whose tasks are `done`:
     ```sh
     ssh <node>.tunn 'git -C "$HOME"/fct/projects/<project> worktree remove --force "$HOME"/fct/projects/<project>.worktrees/<id> 2>/dev/null || (rm -rf "$HOME"/fct/projects/<project>.worktrees/<id> && git -C "$HOME"/fct/projects/<project> worktree prune)'
     ```
