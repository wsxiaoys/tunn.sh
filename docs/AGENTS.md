# Coding agents on a tunn.sh node

Status: describes M5 ([`PLAN-M5.md`](PLAN-M5.md)) · Last updated: 2026-11-26

A tunn.sh room is a star of machines. The one that runs a coding agent does
not have to be the powerful one: the agent needs **reach**, not local compute.
M5 makes another machine in the room as ordinary a place to work as another
directory — the same shell, reached with `ssh -J tunn.sh node+<name>` instead
of a `cd`, running in that machine's environment.

There is no new CLI and no new protocol. The whole integration is a static
skill over the plain `ssh` surface every agent already has.

## The skill

`tunn connect` installs `SKILL.md` into the shared cross-agent directory
`~/.agents/skills/tunn/` (pi, Claude Code, Codex and opencode all scan it
under the Agent Skills standard), with fallback symlinks into
`~/.claude/skills/tunn/` and `~/.config/opencode/skills/tunn/` where those
agents are installed. The skill is **embedded in the `tunn` binary** and
refreshed on every connect, so what is installed always matches the running
client; its frontmatter is marked `metadata.managed-by: tunn connect`
(regenerated on connect — do not hand-edit).

The skill teaches only the *how*: list the room with `ssh tunn.sh info`, then
work on a node with `ssh -J tunn.sh node+<name>`, copy files with `scp`/`rsync`
over the same `-J`, and forward a node's loopback service with `-L` for the
agent's own tooling. It also carries the house rules (work under an agreed
directory, use the node's own toolchain, do not stream large output back, run
long jobs under `nohup`, edit by copy-in/copy-out, batch reads, and do not
wreck a real machine).

The skill never carries a machine list. `ssh tunn.sh info` is the live source
of truth — it lists the nodes the caller can reach, each with its platform and
a short **note** of what it is for, so the agent can match a task to a machine.
Notes are room metadata, edited in the admin TUI; they live in `info`, never in
the cached skill description.

## Identity

An agent runs **on a node machine**, as the user who runs the node, and speaks
with the ssh key that node enrolled with. Its reach is therefore exactly that
key's access — the skill grants nothing new; everything it does, the user's own
shell could already do.

- On your own machines, the node usually enrolled with your own key, so the
  agent inherits *your* admin reach. That is expected: the room is yours and
  the agent runs with your rights.
- To bound an agent on a box you do not fully trust, or in a shared room,
  enrol that node with a **node-only** key (not admin). Then the agent reaches
  only the nodes an admin marked reachable, and cannot manage the room.

`tunn connect` writes a small managed block into the node user's
`~/.ssh/config` that pins this identity for `Host tunn.sh` and defines
`Host node+*` with `ProxyJump tunn.sh`, so `ssh node+<name> '<cmd>'` and `scp`
work without spelling out `-J`. The block is delimited by
`# >>> tunn.sh connect (managed) >>>` / `# <<< tunn.sh connect (managed) <<<`,
rewritten in place on each connect, backed up once to `config.tunn.bak`, and
removed by deleting the block.

A dedicated per-node key (distinct from the human admin key) is a follow-up,
not part of M5.
