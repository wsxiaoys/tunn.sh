# `fct` — Lightweight Multi-Agent Task State CLI over `tunn.sh`

`fct` is a pure local-file, zero-external-dependency Go CLI (`stdlib` only, no `os/exec`) for coordinating multiple coding agents across a `tunn.sh` room using plain files, git worktrees, and SSH recipes in `SKILL.md`.

## Design Philosophy

- **Pure local-file state CLI**: `fct` only reads and writes files under `~/fct` (atomic `state.json`, `brief.md`, `steps/*.md`). Subprocess launching, `rex`/`hc` tab management, cross-node `git bundle` sync, and remote worktree cleanup live in `~/fct/SKILL.md` and `~/fct/crons/*.md` where an agent can handle real-world edge cases cleanly.
- **Agent Node as the single trust hub**: Only the central Agent Node (`agent`) holds SSH keys to runner nodes and GitHub write credentials. Runner nodes (`box-a`, `box-b`, `box-c`) stay restricted—no private keys, no GitHub push tokens, and no node-to-node SSH trust.
- **Streamed cross-node sync**: Cross-node branch transfers pipe `git bundle create -` over SSH from `<from-node>.tunn` through the Agent Node into `<to-node>.tunn` (zero disk usage on the Agent Node, automatic `/tmp` cleanup on the target) via the recipe in `~/fct/SKILL.md`.
- **Node self-description**: Every agent reads `~/.config/tunn.sh/NOTES.md` on first contact with a node to learn its hardware, installed SDKs, and build caveats.
- **Open role names**: `fct start --role <name>` accepts any valid role identifier (`oracle`, `worker`, `reviewer`, `qa`, `docs`, etc.) without requiring per-role config boilerplate.
- **Silent cron polling**: `fct check` prints nothing and exits `0` when no task needs Manager attention (`todo`, `review`, or stale `running`), staying quiet on `backlog`, `need-human`, and `done` so scheduled crons do not wake an LLM unnecessarily.

## Topologies

### Network Topology (Hub-and-Spoke via Agent Node)

```
                     +----------------------+
                     |      GitHub / Git    |
                     +----------+-----------+
                                ^
                                | (write tokens / PRs only here)
                                |
                     +----------+-----------+
                     |  Agent Node (agent)  |
                     |  ~/fct/  (control)   |
                     +----+-----+------+----+
                          |     |      |
        ssh box-a.tunn    |     |      |   ssh box-c.tunn
    +---------------------+     |      +---------------------+
    v                           v                            v
+---------------+       +---------------+            +---------------+
|     box-a     |       |     box-b     |            |     box-c     |
|  (restricted) |       |  (restricted) |            |  (restricted) |
|~/fct/projects/|       |~/fct/projects/|            |~/fct/projects/|
+---------------+       +---------------+            +---------------+
      \______________________/
       git bundle streamed via agent (SKILL.md recipe) — no direct trust
```

### Role Topology (File-Mediated Handoffs)

```
  [Manager / Tab 0 (SKILL.md)]
         |
         |  brief.md + `fct start` -> open rex / hc tab
         v
   +-----------+       steps/01-oracle.md       +-----------+
   |  oracle   | -----------------------------> |  worker   |
   | read-only |                                | read-write|
   +-----------+                                +-----+-----+
                                                      |
                                        steps/02-worker.md
                                                      v
                                                +-----------+
                                                | reviewer  |
                                                | read-only |
                                                +-----+-----+
                                                      |
                         steps/03-reviewer.md (max 3 rounds -> need-human)
                                                      v
                                              [Manager / inbox.md]
```

Roles never talk directly to one another. Each step reads `brief.md` and prior `steps/*.md`, writes its own `steps/NN-<role>.md`, and updates `state.json` via `fct update`.

## Directory Layout

Everything `fct` touches on both the Agent Node and Runner Nodes lives strictly inside `FCT_HOME` (default `~/fct`), avoiding collisions with a developer's own projects directory.

```
~/fct/
├── SKILL.md
├── inbox.md
├── crons/
│   ├── poll-tasks.md
│   └── cleanup.md
├── tasks/
│   └── my-app/
│       └── fix-ios-reconnect/
│           ├── brief.md
│           ├── state.json
│           └── steps/
│               ├── 01-oracle.md
│               ├── 02-worker.md
│               └── 03-reviewer.md
└── projects/
    ├── my-app/
    └── my-app.worktrees/
        └── fix-ios-reconnect/      # branch: task/fix-ios-reconnect
```

## Build

From the repository root:

```sh
go build ./x/fct
```

## CLI Quick Reference

| Command | Description |
| --- | --- |
| `fct init [--force]` | Initialize `FCT_HOME` with default `SKILL.md`, `inbox.md`, and `crons/`. |
| `fct create <project> <id> [--title "..."] [--branch "..."] [--status S]` | Create a new task directory, `state.json` (default status `todo`), `brief.md`, and `steps/`. |
| `fct start <project> <id> --role <role> [--tab <tab>] [--json]` | Pure-state transition: advance `state.json` and print resolved step/file paths for the Manager to launch in a tab. |
| `fct update <project> <id> [--status S] [--role R] [--tab T] [--round N] [--title "..."]` | Atomically update `state.json` and `updated_at`. |
| `fct list [--project P] [--active] [--json]` | List tasks as a table or JSON array (`--active` excludes `backlog` and `done`). |
| `fct show <project> <id>` | Print `state.json` and list existing `steps/*.md` files. |
| `fct check [--stale 30m] [--json]` | Output tasks needing attention (`todo`, `review`, stale `running`); silent exit `0` on `backlog`, `need-human`, `done`, or fresh `running`. |

### Environment Variables

- `FCT_HOME`: Root directory for `fct` state, templates, repos, and worktrees (default: `~/fct`).
