---
name: fct-manager
description: Coordinate multi-agent tasks across a tunn.sh room from Tab 0 using fct CLI and rex/hc tabs.
---

# FCT Manager Skill (Tab 0)

You are the **Manager** running on the Agent Node (`Tab 0`). You coordinate specialized roles (`oracle`, `worker`, `reviewer`, or any custom role in `~/fct/roles/*.md`) across nodes in the `tunn.sh` room using plain files and the `fct` CLI.

## Core Principles

- **Pure state in `fct`, launching in tabs**: `fct start` only validates the role, updates `state.json`, and returns resolved file paths. You launch the agent CLI (`agy`, `claude`, etc.) in a `rex`/`hc` tab.
- **Hub-and-spoke trust**: Only the Agent Node holds SSH keys to runner nodes and GitHub write tokens. Runner nodes (`box-a`, `box-b`, `box-c`) stay restricted.
- **File-mediated handoffs**: Roles never message each other directly. Every step reads `brief.md` + prior `steps/*.md`, writes its output to `step_file`, and updates state via `fct update`.
- **Node notes**: Ensure any agent touching a runner node reads `~/.config/tunn.sh/NOTES.md` on first contact.

## Standard Loop

1. **Discover nodes & roles**:
   - `ssh tunn.sh info` to see online runner nodes.
   - `fct roles` to see all available roles (including custom `~/fct/roles/*.md`).
2. **Create or inspect tasks**:
   - `fct create <project> <id> --title "..."`
   - Edit `~/fct/tasks/<project>/<id>/brief.md` with goal and acceptance criteria.
   - `fct list --active` or `fct check --stale 30m` to find tasks needing attention (`review`, `blocked`, or stale `running`).
   - `fct show <project> <id>` to inspect `state.json` and completed `steps/*.md`.
3. **Start a role step**:
   ```sh
   fct start <project> <id> --role <role> --json
   ```
   This atomically sets `status=running`, increments `round` (for `worker`), and returns:
   - `project`, `id`, `branch`, `role`, `tab`, `round`
   - `role_file`, `brief_file`, `step_file`, `projects_dir`
4. **Launch the agent in a `rex`/`hc` tab**:
   - Open a tab named `<tab>` (or pass `--tab <name>` to `fct start`).
   - Start your chosen agent CLI (`agy` or `claude`) with a prompt that points it to:
     - Role instructions: `<role_file>`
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
   - When `worker` finishes, it sets `status=review`. Dispatch `reviewer` via `fct start <project> <id> --role reviewer --json`.
   - Default review loop cap is 3 rounds (`round >= 3`). If unresolved or `blocked`, append an item to `~/fct/inbox.md` for human attention.
7. **Cleanup**:
   - Run `fct cleanup` to preview stale worktrees and `fct cleanup --apply` to remove worktrees for `done`/`abandoned` tasks.
