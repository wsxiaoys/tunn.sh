# `fct` — Lightweight Multi-Agent Task Orchestration over `tunn.sh`

`fct` is a zero-external-dependency Go CLI (`stdlib` only) for coordinating multiple coding agents across a `tunn.sh` room using plain files, git worktrees, and SSH.

## Design Philosophy

- **Plain primitives over daemons**: Task state lives in JSON (`state.json`), briefs and step handoffs are Markdown files, and terminal sessions run in `rex`/`hc` tabs named `<project>-<id>-<role>`.
- **Agent Node as the single trust hub**: Only the central Agent Node (`agent`) holds SSH keys to runner nodes and GitHub write credentials. Runner nodes (`box-a`, `box-b`, `box-c`) stay restricted—no private keys, no GitHub push tokens, and no node-to-node SSH trust.
- **Streamed cross-node sync**: Cross-node branch transfers pipe `git bundle create -` over SSH from `<from-node>.tunn` through the Agent Node into `<to-node>.tunn` (zero disk usage on the Agent Node, automatic `/tmp` cleanup on the target) — documented as a Manager recipe in `~/fct/SKILL.md` rather than a rigid CLI command.
- **Node self-description**: Every role reads `~/.config/tunn.sh/NOTES.md` on first contact with a node to learn its hardware, installed SDKs, and build caveats.
- **Horizontal role extensibility**: Roles are discovered dynamically from `~/fct/roles/*.md` via YAML frontmatter (`description:` and `mode:`). Adding a new role (for example `qa.md` or `docs.md`) requires no code changes.
- **Silent cron polling**: `fct check` prints nothing and exits `0` when no task needs Manager attention (`review`, `blocked`, or stale `running`), so scheduled crons do not wake an LLM unnecessarily.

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
                         steps/03-reviewer.md (max 3 rounds -> blocked)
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
├── roles/
│   ├── oracle.md
│   ├── worker.md
│   └── reviewer.md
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
| `fct init [--force]` | Initialize `FCT_HOME` with default `SKILL.md`, `inbox.md`, roles, and crons. |
| `fct create <project> <id> [--title "..."] [--branch "..."]` | Create a new task directory, `state.json`, `brief.md`, and `steps/`. |
| `fct update <project> <id> [--status S] [--role R] [--tab T] [--round N] [--title "..."]` | Atomically update `state.json` and `updated_at`. |
| `fct list [--project P] [--active] [--json]` | List tasks as a table or JSON array (`--active` excludes `done`/`abandoned`). |
| `fct show <project> <id>` | Print `state.json` and list existing `steps/*.md` files. |
| `fct roles` | List all roles discovered in `FCT_HOME/roles/*.md`. |
| `fct start <project> <id> --role <role> [--tab <tab>] [--json]` | Pure-state transition: validate role, advance `state.json`, and print resolved step/file paths for the Manager to launch in a tab. |
| `fct check [--stale 30m] [--json]` | Output tasks needing attention (`review`, `blocked`, stale `running`); silent exit `0` when quiet. |
| `fct cleanup [--node <node>] [--apply] [--prune-missing]` | Inspect node worktrees via SSH and prune `done`/`abandoned` tasks (dry-run by default; `--prune-missing` includes untracked worktrees). |

### Environment Variables

- `FCT_HOME`: Root directory for `fct` state, templates, repos, and worktrees (default: `~/fct`).
