# PLAN — tunn.sh (M5)

Status: **draft** · builds on [`archive/PLAN-M4.md`](archive/PLAN-M4.md) ·
Last updated: 2026-11-26

No backward compatibility (as in M2–M4): the ssh surface, `info` output and
the skill text are a developing interface.

**M5 in one line:** an agent already runs commands in a shell and builds
things that are not in its cwd; tunn.sh makes **another machine** just as
ordinary a place to do that. A small static **skill** teaches it that the
room's other machines are reachable — list them with `ssh tunn.sh info`, then
work on any of them with the plain `ssh -J tunn.sh` it already has. Nothing to
install on the agent side beyond the skill; the room is the workspace.

```
  node machine (runs a coding agent)
    pi · claude · codex · opencode
          │  reads ~/.agents/skills/tunn/SKILL.md
          ▼
    ssh -J tunn.sh node+<name> '<cmd>'      ← stock ssh, already installed
    scp -J tunn.sh node+<name>:…
          │
          ▼
    tunn.sh  (blind relay, E2EE end to end)
          │
          ▼
    another node in the room
```

---

## 1. Why

An agent already builds things that are not in its cwd: it runs a command in a
shell, points it at another directory, and uses that directory's environment.
Working on **another machine** is the same move — same shell, same commands,
just `ssh -J tunn.sh node+<name>` in place of a `cd`, running in that machine's
environment. tunn.sh's room is what makes that second move ordinary, and this
milestone is only the documentation that tells the agent it is available.

A room is a **star of machines**, and the one that runs the coding agent does
not have to be the powerful one. The product was shaped for exactly this: an
agent needs **reach**, not local compute.

- **An agent is long-running; a big machine is bursty.** The agent should stay
alive for days, holding context and sessions, so a cheap low-resource remote
box that never sleeps is the natural host. The GPUs, the RAM and the fast
disks can come and go around it.
- **Heavy lifting belongs on the machine that is good at it.** Compile, test,
render, train — dispatch to a connected node instead of the agent's own box.
- **A long-running lead agent, plus boxes.** The shape we are aiming at is a
  lead agent on an always-on box and a set of machines it dispatches to — no
  laptop required. The lead keeps the context and drives work across the room.

A natural next step, left out of M5, is to **spawn cloud compute into a room**
on demand — spin up a node for the lead or for a heavy job instead of relying
on a box that is already there. M5 only exposes reach to whatever room exists.

tunn.sh already makes that reach real — E2EE, no account — but the agent does
not know it exists, and if it did it would not know the house rules. The whole
integration is therefore a piece of **documentation plus a machine-readable
node list**; the data plane is `ssh -J`, which every agent already has.

This is the least-code way to make one agent's workspace the whole room:
- **the plain ssh surface** — the agent's existing shell and `ssh` are the tool;
- **no bespoke CLI** — `node+<name>` and `-J` are the product;
- **another machine, not a new concept** — it is a shell and a directory, one
  hop away;
- **no stale machine list in the skill** — live state comes from `ssh tunn.sh info`.

The earlier "mesh" design (pre-rename sessions, 2026-11-23) considered a
virtual sshd (`node+<name>@tunn.sh`, with `exec` / pty / sftp over the frame
protocol) and dropped it from v1. The `-J` surface gives the same reach with
no server-side virtual sshd, so the skill is the whole integration. M5
revisits only the documentation and discovery around it, not that decision.

---

## 2. Scope

| In M5 | Not in M5 (→ [`BACKLOG.md`](BACKLOG.md)) |
| --- | --- |
| One static `SKILL.md` teaching the ssh-`-J` surface and house rules | A typed-tool / API front end |
| The existing `ssh tunn.sh info` as the agent's discovery (no new code) | `info --json` / a public REST API / `api.tunn.sh` |
| A per-node text **note** (its intended use), TUI-editable, shown in `info` | Rich node metadata (CPU/GPU/health) beyond a free-text note |
| The node installs the skill itself (`tunn connect`); no separate installer | Per-agent marketplace / packaging |
| A generated ssh config so the agent speaks with the node's identity | A dedicated node key + per-node grant (`list`/`exec`/`forward`) for agent identities |
| e2e: an agent (headless harness) reaches another node end to end | P2P / NAT traversal; mobile access |

---

## 3. The skill

One file, `SKILL.md`, that teaches only the *how*: how to treat another
machine like another cwd — the same shell and commands, reached with
`ssh -J tunn.sh node+<name>`, running in that machine's environment. It never
carries a machine list — the agent fetches that itself with `ssh tunn.sh info`
(§4).

**Front matter.** `name`, `description` and a small `metadata` marker,
following the Agent Skills standard so pi, Claude Code, Codex and opencode
surface it. The description is the **routing surface** — most agents put only
`name` + `description` into context at session start — so it carries the
capability, the triggers, the room name and the `info` command, but **not** the
node list (M5-D6):

```yaml
---
name: tunn
description: >-
  Reach and operate the other machines in your tunn.sh room from this one.
  When the user asks to run or build something on a remote machine, to read
  or edit files in a directory on another host, or to offload heavy work,
  start with `ssh tunn.sh info` to list the room's nodes, then work on them
  over end-to-end-encrypted ssh: commands and shells via
  `ssh -J tunn.sh node+<name>`, files via scp/rsync over the same `-J`, a
  node's loopback service via `-L`. Use also when the user names a machine
  or mentions the room (hazy-gecko-59).
metadata:
  managed-by: tunn connect   # regenerated on connect; do not hand-edit
---
```

The generic "remote machine / another host / remote dir" trigger is what lets a
cold proper noun in the user's message still activate the skill; `info` then
resolves it against the live room. Literal node names are deliberately absent
(see M5-D6 and open question 4).

**The surface** (the commands the skill documents):

| Goal | Command |
| --- | --- |
| list the room's nodes | `ssh tunn.sh info` |
| run a command on a node | `ssh -J tunn.sh node+<name> '<cmd>'` |
| a login shell on a node | `ssh -J tunn.sh node+<name>` |
| copy files | `scp` / `rsync` / `sftp` over the same `-J` |
| use a loopback service on a node | `ssh -N -L <port>:127.0.0.1:<port> -J tunn.sh node+<name>` |

**Choosing a node.** `info` shows each node's **note** — a short, human-written
purpose ("gpu: training", "build: rust+go"). The agent matches the task to a
note before acting and asks the user when nothing fits; that is how work finds
the right machine without the skill carrying a machine list (M5-D6, M5-D7).

The forward is for the **agent's own tooling** — bind the service on the
agent's machine and `curl` / test it there. It is not a browser handoff: the
node the agent runs on is often remote and headless, and the human may be a
remote client too, so there is no local browser to point at the port. (The
browser/human path to a node's apps is the existing human `ssh -L` flow, not
something the skill teaches.)

**House rules** (the part that makes an autonomous agent usable here, not
just possible):

- work under an agreed directory on the node, not the node's `$HOME` root;
- the node is **another environment**: its shell, `PATH` and toolchain are its
  own — use them as they are, don't assume your local ones or reinstall to
  match;
- **do not stream large output back**: redirect to a remote file and
  `tail` / `grep` it over a second `ssh`;
- run long jobs with `nohup` (or a session manager) and poll the log;
- edit a remote file by copying it here, using the agent's normal edit tools,
  and copying it back — no in-place `sed` over `ssh`;
- every command costs a fresh `ssh -J`; batch related reads into one call;
- **do not wreck the node**: it is a real machine — almost always one of your
  own, not a disposable scratch VM — so leave state you did not create alone.

The skill stays small on purpose. If a rule needs code, it belongs in tunn.sh,
not in the skill.

---

## 4. Discovery: `ssh tunn.sh info`

No new code. The existing `info` already prints exactly what the agent needs —
the room, the caller, and one line per reachable node — and a model reads that
table directly:

```sh
$ ssh tunn.sh info
room hazy-gecko-59 · you are lead · nodes you can reach

gpu-1     linux/amd64   gpu: training     ssh -J tunn.sh gpu-1
build-2   linux/amd64   build: rust+go    ssh -J tunn.sh build-2
mac       offline       laptop: light work
```

The skill says "run `ssh tunn.sh info`", nothing more. It is filtered like the
TUI (`mesh.Reachable` for the caller), so it never lists a node the agent
cannot reach. The **note** is room metadata (server-side, TUI-edited), so it
lives in `info` and not in the skill — always current, and the agent's way to
tell one machine from another.

**Why not `--json`:** M5 has no programmatic consumer — the skill is read by a
model, not a script, and no app integration is in scope. A structured listing
stays in the backlog (`BACKLOG.md`, "read-only listing for app integrations")
and can be added when something actually needs it. Until then `info` is one
surface to keep correct, not two.

---

## 5. Identity: the agent speaks as the node

The agent runs **on a node machine**, as the user who runs the node. For
`ssh -J tunn.sh node+<target>` to authorize, the caller key must be a room
member, so the agent's reach is exactly the access that key already has.

M5 v1 does not invent a new identity. `tunn connect` already dials tunn.sh
with the machine's ssh identity (`TUNN_SSH`, default `ssh`), so the agent
should use that same identity for its own `-J` calls. What is missing is a
way to make it explicit and stable for a tool:

- `tunn` writes a small managed block (or drop-in include) into the user's
  ssh config that pins the identity and the target form the skill documents:

  ```sshconfig
  Host tunn.sh
    IdentityFile <the key tunn connect uses>      # outer hop
  Host node+*
    ProxyJump tunn.sh                             # target hop
    IdentityFile <same>
  ```

  With that in place `ssh node+<name> '<cmd>'` and `scp` just work, and the
  skill can teach either the explicit `-J` form or the short one.

**The key is the machine's identity.** If a node enrolled with an admin key —
the usual case on your own laptop, where one key is both your admin identity
and the machine's node identity — the agent on it inherits *your* admin reach.
That is fine: the room is yours and the agent runs with your rights. The case
worth bounding is an agent on a box you do not fully trust, or a room shared
with others; there, enrol that node with a **node-only** key (not admin), so
its reach is the `Reachable` flag. A dedicated node key is the follow-up (§8),
not needed for the common case.

---

## 6. Delivery and sync

**Install.** The node installs it — there is no separate command. When
`tunn connect` runs (interactive or `--daemon`), it writes the embedded
`SKILL.md` to the shared cross-agent location `~/.agents/skills/tunn/`, which
pi, Claude Code, Codex and opencode all scan under the Agent Skills standard,
and refreshes it on each connect/upgrade. Symlinks (or copies) go into
`~/.claude/skills/tunn/` and the opencode config dir as fallback. The skill
lives in the `tunn` binary (one source of truth), so what is installed always
matches the running client, and the node needs no extra step to remember. The
frontmatter marks it `metadata.managed-by: tunn connect`, so a reader can tell
where it came from and that hand-edits are overwritten.

Because the skill is embedded, **the skill upgrade rides the client upgrade**.
The server's welcome names the served client's build; a daemon whose binary
differs re-runs the bootstrapper and replaces itself (`upgradeAvailable` →
`reinstall`). A skill change *is* a new build, so the same mismatch that
upgrades the binary re-writes `SKILL.md` on the next connect — no separate
version of the skill to track.

**Sync.** The skill must not drift from the CLI. Two guards:

- the commands in the skill are the *stable* ones (`info`, `-J`, `-L`, `scp`);
  anything new and unstable stays out of the skill;
- an e2e test parses the commands out of the embedded skill and **runs them**
  against a throwaway room, so renaming a command fails CI instead of leaving
  the skill wrong.

---

## 7. Safety

- **Reach is the key's access.** A node-only caller reaches only targets an
  admin marked `Reachable` (`mesh.Allowed`); your own admin key reaches what
  you reach. The skill never widens this; it documents it.
- **The skill grants nothing.** It is text. Everything it does, the user's
  shell could already do; there is no new capability to steal.
- **Reach follows the key the node enrolled with.** On your own machines that
  is your own key and your own room, so the agent inheriting your rights is
  expected. The case to bound is an agent on a box you do not fully trust, or a
  shared room: enrol that node with a node-only key. A narrower per-node grant
  (list / exec / forward) is in the backlog, not M5.
- **Large-file / long-job hygiene** is in the skill because an agent that
  streams a 2 GB build log over `-J` is a real failure mode, not a style
  preference.
- **Another machine is not another scratch dir.** The cwd analogy stops at the
  shell prompt: a node is a real machine — usually your own, holding your
  state — not disposable. The house rules (§3) exist so an agent does not
  treat it as one.

---

## 8. Phases

### M5.1 — Node notes
- [ ] `store.Member.Note` (free text) persisted in the room; TUI editor for a
      node; note visible next to the node in the TUI.
- [ ] `ssh tunn.sh info` prints the note per node; tests for online/offline.

### M5.2 — Identity
- [ ] `tunn` writes the managed ssh-config block for the node's identity
      (idempotent, backed up, removable).
- [ ] `ssh tunn.sh info` stays the discovery surface the skill quotes; no
      `--json`.

### M5.3 — The skill
- [ ] `SKILL.md` embedded in `tunn` (and checked in at a path the repo can
      diff).
- [ ] `tunn connect` (and `--daemon`) writes the embedded `SKILL.md` to
      `~/.agents/skills/tunn/` and refreshes it on upgrade; fallback links
      where relevant.
- [ ] e2e parses the skill's commands and runs them against a throwaway room.

### M5.4 — Safety and docs
- [ ] Document the identity model: the agent runs with the key the node
      enrolled with, so its reach is that member's access; a node-only key is
      the way to bound it.
- [ ] Manual check: run a real agent (pi) on a node on an unrelated task that
      needs a second machine, and confirm it discovers and uses the room.

---

## 9. Open questions

1. **Identity.** Is the node's existing ssh identity enough (M5 v1), or does
   an agent need its own low-privilege key now? The backlog's "is exec routed
   through the node daemon" is answered **no** — plain `-J` with the node's
   identity — but a dedicated **node key** (distinct from the human's admin
   key) would make the admin-key caveat disappear. Defer to M6?
2. **Skill placement.** `~/.agents/skills` as the single source with symlinks,
   or per-agent copies? Symlinks break if an agent rewrites the tree; copies
   drift. The `connect` install can re-run on upgrade.
3. **Short vs explicit commands.** Teach `ssh -J tunn.sh node+<name>` (no
   config) or the `node+*` ssh-config alias (shorter, needs install)? The
   skill can teach `-J` and mention the alias.
4. **Literal node names in the skill.** If an agent still misses a
   human-named node, render the current names into the **body** at `connect`
   (from `ssh tunn.sh info`), never the description. The node does not receive
   the room's node list today, so this needs a source or a subprocess.
5. **Who edits a note, and where does it live?** M5 v1: an admin edits any
   node's note in the TUI, stored server-side in the room. Alternatives: a
   member edits their own node; or the node carries its note so it survives
   leave/rejoin. Should the web room view show it too?

---

## 10. Decisions

| # | Decision | Rationale |
| --- | --- | --- |
| M5-D1 | The integration is a **static skill** over the plain ssh `-J` surface; no bespoke CLI or typed-tool layer. | The data plane already exists and every agent has `ssh`; a server-side front end adds surface for no reach. |
| M5-D2 | Live state comes from the existing **`ssh tunn.sh info`**; no `--json`. | A model reads the small table directly; M5 has no programmatic consumer, so a second format is surface without a user. |
| M5-D3 | The agent speaks with **the node's own identity**; M5 does not add a new key. | `tunn connect` already dials with it; the node's reach (`Node` + `Reachable`) is the intended gate. A dedicated key is a follow-up. |
| M5-D4 | The skill is **embedded in `tunn`** and installed by `tunn connect` itself; a test runs its commands. | No separate installer to remember; one source of truth, no drift from the CLI, no version skew between skill and client. |
| M5-D5 | Delivery targets `~/.agents/skills/tunn/` with fallback links, not a per-agent format. | The Agent Skills standard is shared by pi, Claude Code, Codex and opencode; one file serves all. |
| M5-D6 | The `description` carries the room name and a generic machine-name trigger, **never the node list**; live nodes come from `ssh tunn.sh info` in the body. | Descriptions are cached for the whole session, so a node list there rots — worst for the long-running lead agent. The body is re-read on each activation, so live data lives there. |
| M5-D7 | Each node carries a free-text **note** (its intended use) in the room store, edited in the TUI and shown in `info`; never in the skill. | The note is the semantic handle that lets an agent match a task to a machine, so names need not live in the cached description (M5-D6). It is room metadata, so `info` stays the source of truth. |
