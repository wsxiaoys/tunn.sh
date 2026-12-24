# `fct` — Lightweight Multi-Agent Task Orchestration over `tunn.sh`

`fct` is a zero-external-dependency Go CLI (`stdlib` only) for coordinating multiple coding agents across a `tunn.sh` room using plain files, git worktrees, and SSH.

## Design Philosophy

- **Plain primitives over daemons**: Task state lives in JSON (`state.json`), briefs and step handoffs are Markdown files, and terminal sessions run in `rex`/`hc` tabs named `<project>-<id>-<role>`.
- **Agent Node as the single trust hub**: Only the central Agent Node (`agent`) holds SSH keys to runner nodes and GitHub write credentials. Runner nodes (`box-a`, `box-b`, `box-c`) stay restricted—no private keys, no GitHub push tokens, and no node-to-node SSH trust.
- **Streamed cross-node sync**: `fct sync` pipes `git bundle create -` over SSH from `<from-node>.tunn` through the Agent Node directly into `<to-node>.tunn` (zero disk usage on the Agent Node, automatic `/tmp` cleanup on the target).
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
|  ~/projects/  |       |  ~/projects/  |            |  ~/projects/  |
+---------------+       +---------------+            +---------------+
      \______________________/
       git bundle streamed via agent (`fct sync`) — no direct trust
```

### Role Topology (File-Mediated Handoffs)

```
  [Manager / Human]
         |
         |  brief.md + `fct dispatch` (rex / hc tab)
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

### Control Plane (`FCT_HOME`, default `~/fct`)

```
~/fct/
├── inbox.md
├── roles/
│   ├── oracle.md
│   ├── worker.md
│   └── reviewer.md
├── crons/
│   ├── poll-tasks.md
│   └── cleanup.md
└── projects/
    └── my-app/
        └── tasks/
            └── fix-ios-reconnect/
                ├── brief.md
                ├── state.json
                └── steps/
                    ├── 01-oracle.md
                    ├── 02-worker.md
                    └── 03-reviewer.md
```

### Worktrees on Runner Nodes (`FCT_PROJECTS`, default `~/projects`)

```
~/projects/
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
| `fct init [--force]` | Initialize `FCT_HOME` with default roles, crons, and `inbox.md`. |
| `fct create <project> <id> [--title "..."] [--branch "..."]` | Create a new task directory, `state.json`, `brief.md`, and `steps/`. |
| `fct update <project> <id> [--status S] [--role R] [--tab T] [--round N] [--title "..."]` | Atomically update `state.json` and `updated_at`. |
| `fct list [--project P] [--active] [--json]` | List tasks as a table or JSON array (`--active` excludes `done`/`abandoned`). |
| `fct show <project> <id>` | Print `state.json` and list existing `steps/*.md` files. |
| `fct roles` | List all roles discovered in `FCT_HOME/roles/*.md`. |
| `fct dispatch <project> <id> --role <role> [--cmd "..."] [--dry-run]` | Compute next step file & tab, run launch command with `FCT_*` env vars, and update `state.json`. |
| `fct sync <project> <id> <from-node> <to-node> [--base origin/master] [--dry-run]` | Stream an incremental `git bundle` between nodes over SSH via the Agent Node. |
| `fct check [--stale 30m] [--json]` | Output tasks needing attention (`review`, `blocked`, stale `running`); silent exit `0` when quiet. |
| `fct cleanup [--node <node>] [--apply]` | Inspect node worktrees via SSH and prune `done`, `abandoned`, or missing tasks (dry-run by default). |

### Environment Variables

- `FCT_HOME`: Control directory (default: `~/fct`).
- `FCT_PROJECTS`: Projects root (default: `~/projects`).
- `FCT_DISPATCH_CMD`: Default shell command template executed by `fct dispatch` when `--cmd` is omitted.
- Dispatch environment exported to the launched command: `FCT_PROJECT`, `FCT_TASK_ID`, `FCT_ROLE`, `FCT_ROLE_FILE`, `FCT_BRIEF_FILE`, `FCT_STEP_FILE`, `FCT_TAB`.
