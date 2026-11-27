# PLAN — tunn.sh (M8)

Status: **planned** · no code yet
Last updated: 2026-11-27

No backward compatibility (as in M2–M7): the ssh surface is a developing
interface. M8 adds no persisted format — the ssh config block already exists
(M5.2); M8 changes its shape and promotes what it enables.

**M8 in one line:** the canonical way to address a node becomes
**`<relay>+<node>`** — `ssh tunn.sh+tinybox` — a *single stock-ssh target*
with no `-J` and no quoting, so any tool that takes an ssh host (a terminal,
`scp`, an IDE, `herdr machine add`, a coding agent) can reach a node through
tunn.sh without knowing how tunn.sh works. To make the short form work,
`connect` installs the ssh config block that defines it, alongside the skill
it already installs.

```
  today                                     M8
  ─────                                     ──
  ssh -J tunn.sh node+<name> '<cmd>'        ssh tunn.sh+<name> '<cmd>'
   └ two tokens, `-J`, opaque prefix        └ one target; the relay and the
                                               node are both visible in it

  scp -J tunn.sh ./f node+<name>:~/         scp tunn.sh+<name>:~/ ./f
  herdr machine add <???>                    herdr machine add tunn.sh+tinybox
```

---

## 1. Why

M8 is an **ssh-interface cleanup**, not a new feature. A node is reached today
with a *recipe* — `ssh -J tunn.sh node+tinybox` — because the target
(`node+tinybox`) and the hop (`-J tunn.sh`) are two separate things the caller
must know and compose. That works, but it is not an address: there is no single
string that *names* a node, so nothing that speaks ssh can simply be pointed at
one.

`node+<name>` was itself a workaround (M2, D18) for one hazard: a `Host <name>`
block in `~/.ssh/config` rewrites a bare target, so `node+` picked a target a
local block is unlikely to match. It solved that and left the interface
two-token and opaque.

The interface should carry the address instead: **one target string, no `-J`,
no quoting.** `<relay>+<node>` is that string — `tunn.sh+tinybox` names the
relay *and* the node, stays rewrite-immune (no `Host tinybox` block matches
it), and drops into anything that takes an ssh host. The `-J` hop moves into
the caller's ssh config, installed by `connect`; where there is no block, the
explicit `ssh -J tunn.sh node+<name>` still works (§2).

That a tool can then be pointed at the node — `herdr machine add <target>`,
pi-subagents' `machine:` running plain `ssh <target>`, an IDE, `scp`, `rsync`,
`sshfs` — is the *proof* a one-token target matters, not the goal. Those
consumers take one ssh host and no `-J` passthrough; the address is what makes
them work.

---

## 2. The address: `<relay>+<node>` (short) / `node+<node>` (with `-J`)

`<relay>` is the tunn.sh front-end host (`Public.Host`); `<node>` is the node
name. The separator is the first `+`; node names cannot contain `+`
(`store.ValidName`).

```
tunn.sh+tinybox        node tinybox on the default relay
gpu.example+box-7       node box-7 on a self-hosted relay
```

It resolves two ways, and both send the **same target string** to the relay:

| Caller has… | Command | How |
| --- | --- | --- |
| the ssh config block (any node that ran `connect`) | `ssh tunn.sh+tinybox` | `Host tunn.sh+*` → `ProxyJump tunn.sh` |
| nothing installed, stock ssh | `ssh -J tunn.sh node+tinybox` | explicit `-J`; `node+` is the no-repetition marker |

The second row is what makes "**everywhere**" true: a CI runner, a fresh
laptop, a peer that never enrolled, or a tool you cannot configure still
reaches the node with only stock `ssh` — and without the bare-name rewrite
hazard, because the target carries a `+`, not a bare name.

**Relay side — why M8 touches the server at all.** The target is resolved *on
the relay*: the sshd hands the direct-tcpip target to `Mesh.Resolve` →
`ParseTarget`, which today **hardcodes** the prefix as `TargetPrefix = "node+"`
(M2, D18). Send it `tunn.sh+tinybox` and it does
`TrimPrefix(host, "node+")`, misses, and rejects the string as a bad node name.
So the server edit is **unavoidable, and it is unavoidable precisely because
`node+` is a literal in the relay**. (The only way to dodge it is a client-side
`ProxyCommand` that rewrites `tunn.sh+tinybox` back to `node+tinybox` before the
hop; `HostName` cannot interpolate `%h`, so that means a config snippet on every
caller — not worth it.)

What that literal changes *into* is the real decision. M8 keeps **two** target
forms, because each reads well where it is used:

- with the config block, the short form is `ssh tunn.sh+tinybox` — the relay is
  *in* the target, which is what a tool that only sees one token wants;
- with stock ssh, the form is `ssh -J tunn.sh node+tinybox` — `-J` already names
  the relay, so repeating it (`tunn.sh+tunn.sh+…`) reads badly; `node+` is the
  short marker where the relay is already given.

So `ParseTarget` accepts **exactly two prefixes** — `<relay>+` and `node+`.
`<relay>` is the relay's own configured host (`Public.Host`), so the product
accepts `tunn.sh+` and a self-hosted relay accepts `<its host>+`; `node+` is the
`-J` form, where the relay is already named. Anything else — a bare name or any
other prefix — is refused. The prefix is a small, closed set, not free-form
decoration. Deriving `<relay>` from the config (rather than hardcoding the
string `tunn.sh`) is the only thing that keeps a self-hosted relay working, at
no cost.

---

## 3. `connect` — three jobs, one command

`ssh tunn.sh connect --daemon | sh` already does three things; M8 makes the
ssh config part of the documented contract and changes the block it writes.

| # | Job | Where |
| --- | --- | --- |
| 1 | **Start the client** — foreground, or install the autostart daemon | `node.Run` / `node.InstallDaemon` |
| 2 | **Write the ssh config block** — pin the identity, define `Host <relay>+*` | `node.InstallSSHConfig` (M5.2) |
| 3 | **Install the agent skill** — `~/.agents/skills/tunn/SKILL.md` (+ per-agent links) | `node.installSkill` (M5-D4) |

The managed block (`~/.ssh/config`) becomes:

```
# >>> tunn.sh connect (managed) >>>
Host tunn.sh
  IdentityFile ~/.ssh/id_rsa
Host tunn.sh+*
  ProxyJump tunn.sh
  IdentityFile ~/.ssh/id_rsa
# <<< tunn.sh connect (managed) <<<
```

`<relay>` here is the **configured** `--server` host, so a self-hosted relay
writes `Host gpu.example+*`. Rewriting is in place by the markers, so the next
`connect` replaces any old `node+*` block.

### The block installer, shared — `ssh tunn.sh ssh-config | sh`

A room owner is not a node, so its own `connect` never runs and it would have
no block. One small server command serves the block as a **local shell
snippet**, run by the caller's own shell — no `tunn` binary, mirroring the
`connect | sh` idiom:

```sh
ssh tunn.sh ssh-config | sh
```

It is idempotent (creates `~/.ssh`, replaces the managed block by its markers)
and, for a caller that is not enrolling a node, omits `IdentityFile`:
`Host <relay>+* → ProxyJump <relay>` is the whole of it.

`connect` **reuses the same generator** for nodes: the identical snippet (with
the node's `IdentityFile` line) is the node's config step. One block format,
one installer; `ssh-config` is just its standalone entry point.

---

## 4. Surfaces

**Used as a target (documented in the skill, `info`, and `writeHelp`):**

```sh
ssh tunn.sh+<name> '<cmd>'                 # run a command
ssh tunn.sh+<name>                         # login shell
scp ./file tunn.sh+<name>:~/work/          # copy
rsync -az ./dir/ tunn.sh+<name>:~/work/d/  # sync
ssh -N -L <port>:127.0.0.1:<port> tunn.sh+<name>   # forward a loopback service

# stock ssh, no config block (the relay is in -J, so no need to repeat it):
ssh -J tunn.sh node+<name> '<cmd>'
```

**Third-party payoff (documented as an example, not a dependency):**

```sh
herdr machine add tunn.sh+tinybox --label tinybox --remote-session subagents
```

then a pi-subagents `machines` entry keyed `tinybox`. *(This needs a Herdr
server — and for a native Pi child, Pi + pi-subagents — on the node. M8 does
not install any of that; see §7.)*

**Code / docs sweep** (`node+` → `<relay>+` for the short form; `node+` stays
in the `-J` form):

| File | Change |
| --- | --- |
| `internal/mesh/mesh.go` | `ParseTarget` accepts exactly `<relay>+` (`Public.Host`) and `node+` and refuses the rest; `ErrBadTarget` copy; `JumpCmd` emits the `<relay>+` form |
| `internal/node/sshconfig.go` | `Host <relay>+*` (prefix from the configured server) |
| `internal/server/sshconfig.go` (new) | `ssh tunn.sh ssh-config` serves the idempotent block installer; `connect` reuses the same generator |
| `internal/server/server.go` | `writeHelp`: the short form, the `-J` fallback, and `ssh-config` |
| `internal/server/info.go` | `info` prints `ssh <relay>+<name>` (via `JumpCmd`) |
| `internal/tui/view.go` | the `ssh_config clash` row |
| `internal/node/SKILL.md` | all commands; the "explicit form" paragraph gains the `-J` fallback; relay as `{{server}}` |
| `internal/mesh/mesh_test.go`, `internal/node/sshconfig_test.go`, `internal/server/…_test.go`, `e2e/e2e_test.go`, `e2e/skill_test.go` | prefix + config-block + `-J`-fallback + `ssh-config` cases |
| `docs/BACKLOG.md` | the `Host node+*` → `ProxyCommand tunn dial` bullet targets the new wildcard |

**The block reaches every role.** A node gets it from `connect`; a room owner
that is not a node gets it from the served installer (§3):

```sh
ssh tunn.sh ssh-config | sh
```

So `info`, `writeHelp`, and the TUI can print the short `ssh <relay>+<name>`
form, and `writeHelp` lists `ssh-config` as the one-time setup that makes it
work. The `ssh -J <relay> node+<name>` form stays documented as the fallback for
a caller that has run neither (a fresh shell, or a tool that will not take
`+`).

---

## 5. Scope

| In M8 | Not in M8 |
| --- | --- |
| `<relay>+<node>` as the parsed, printed, documented target | Installing Herdr/Pi on nodes (operator's call — §7) |
| `ParseTarget` accepts exactly `<relay>+` and `node+` | Any protocol/wire change (the target string is ssh's) |
| The managed block defines `Host <relay>+*`; `connect` documents its 3 jobs | A `tunn` client flag; the client never sees the prefix |
| `ssh tunn.sh ssh-config | sh` — the shared block installer | Multi-room ssh config (one block, one relay — pre-existing) |
| `info` / `writeHelp` / TUI / skill / tests on the new form | LAN-direct `ProxyCommand` (BACKLOG; rides the new wildcard) |
| The Herdr / pi-subagents example in docs | |

---

## 6. Phases

### M8.1 — Relay parsing
- [ ] `ParseTarget`: accept exactly two prefixes — `<relay>+` (from
      `Public.Host`) and `node+` — and refuse bare names and any other prefix;
      update `ErrBadTarget` and its tests.

### M8.2 — Client config block
- [ ] `managedBlock`: `Host <relay>+*` (from the configured server);
      refresh-in-place replaces the old `node+*`; tests.
- [ ] `ssh tunn.sh ssh-config | sh`: a served, idempotent block installer (no
      `IdentityFile`); `connect` reuses the same generator for nodes.
- [ ] `JumpCmd` emits `ssh <relay>+<name>`; `info` and `writeHelp` follow.

### M8.3 — Skill + docs
- [ ] `SKILL.md`: `ssh <relay>+<name>` for the short form and `ssh -J <relay>
      node+<name>` for the stock-ssh form; template the relay as `{{server}}`.
- [ ] `writeHelp` / `info` / TUI: short form + `-J` fallback; `writeHelp` lists
      `ssh-config` as the one-time setup.
- [ ] Document `connect`'s three jobs (client, ssh config block, skill) in the
      repo docs.
- [ ] The Herdr / pi-subagents example; update the BACKLOG wildcard bullet.

### M8.4 — e2e
- [ ] `ssh -J tunn.sh node+<name>` works with **no** config block; `ssh
      tunn.sh+<name>` works from a config block alone (M5.2 test, renamed).
- [ ] `ssh tunn.sh ssh-config | sh` on a fresh machine installs the block, and
      the short form then works — with no `tunn` binary present.
- [ ] A `Host <name>` clash is bypassed by both `node+<name>` and
      `tunn.sh+<name>`.
- [ ] `info` / `writeHelp` print the short form; the skill's commands run.

---

## 7. The thinking, demonstrated — Herdr / Rex by hand

M8 is only the **address and the ssh config that backs it**; what a node runs
afterwards is a separate concern. But the value of a *single token* is easiest
to see by writing the integration both ways. Neither tool takes `-J` — both
shell out to `ssh` — so the jump has to live in ssh config either way.

**Without the one-token target** (the `-J` recipe is the only address), every
caller hand-writes a jump-configured alias *per node* before either tool works:

```
# ~/.ssh/config — written by hand, once per node
Host tunn-tinybox
  HostName node+tinybox        # the old target form
  ProxyJump tunn.sh
  User meng
  IdentityFile ~/.ssh/id_rsa
```

```sh
herdr machine add tunn-tinybox --label tinybox --remote-session subagents
rex   hosts add tinybox ssh://tunn-tinybox
```

**With `<relay>+<node>`**, `connect` wrote the block once and the target itself
carries the relay, the hop, and the node:

```sh
herdr machine add tunn.sh+tinybox --label tinybox --remote-session subagents
rex   hosts add tinybox ssh://tunn.sh+tinybox
```

(`rex server install ssh://tunn.sh+tinybox` is the one-step form that also
installs Rex on the node. A caller without the block still needs the alias —
§4 caveat.)

**Why the config block is the *only* general home for the hop.** Neither tool
can express a jump in the token it accepts: Herdr's `machine add` takes one
destination and hands it to system `ssh` (only `--label` / `--remote-session`),
and Rex's `ssh://` is `[USER@]HOST[:PORT][/SOCKET]` with no jump component —
while OpenSSH itself has no inline jump in a destination. Rex runs *your* ssh
and its Remote Hosts → SSH settings cover the agent, not ssh args, so it also
delegates to ssh config. The lone escape hatch is Rex's `unix://` endpoint on
the local end of an explicit forward:

```sh
ssh -N -J tunn.sh node+tinybox -L /tmp/rex-tinybox.sock:<remote rex socket>
rex hosts add tinybox unix:///tmp/rex-tinybox.sock
```

That moves `-J` off the command line, but needs a live forward to babysit — not
a net win — and Herdr has no equivalent. So the block is what makes the hop
expressible once, for every consumer.

What a node then runs — pi-subagents `machine:` over Herdr/Rex, an IDE server,
anything else — is out of M8. `herdr machine add` is the illustration, not a
deliverable, and installing Herdr/Pi on a node stays the operator's per-node
choice.

---

## 8. Open questions

1. **Template the relay into the skill.** `SKILL.md` currently hardcodes
   `tunn.sh`; the short form embeds the relay, so a self-hosted relay needs
   `{{server}}`. Add the placeholder now? (Leaning yes — same reason `{{room}}`
   exists.)
2. **How prominent is the `-J` form?** It is the fallback for a caller that has
   run neither `connect` nor `ssh-config`, and for a tool that rejects `+`. It
   is the preferred spelling there (`-J tunn.sh node+…`, not
   `tunn.sh+tunn.sh+…`). (Leaning: its own line in the skill's "Work on a
   machine" block, not a footnote.)
3. **Does `<relay>+` appear anywhere a `+` is illegal?** Some ssh wrappers parse
   hostnames strictly. Herdr accepted `node+tinybox`, so `+` is fine there; the
   `-J node+` fallback covers anything that is not.

---

## 9. Decisions

| # | Decision | Rationale |
| --- | --- | --- |
| M8-D1 | The canonical node address is **`<relay>+<node>`**, one ssh target usable by humans and tools alike. | Tools take one target, not an `ssh -J …` recipe; the prefix names the relay. |
| M8-D2 | The relay accepts **exactly two prefixes**: `<relay>+` (its configured `Public.Host` — `tunn.sh+` on the product) and `node+`. | A small closed set, not free-form: strict and intentional, while deriving `<relay>` from the config keeps self-hosting free (`node+` serves the `-J` form). |
| M8-D3 | `connect` **installs the ssh config block** (`Host <relay>+* → ProxyJump`), alongside the skill and the client. | It already does (M5.2); M8 makes it a documented part of `connect` and changes its shape. |
| M8-D4 | The no-config form is **`ssh -J tunn.sh node+<node>`** (not `tunn.sh+tunn.sh+…`), first-class. | `-J` already names the relay; repeating it in the target reads badly, and the `+` still dodges a bare-name rewrite. |
| M8-D5 | Herdr / pi-subagents is a **documented consumer, not a dependency**. | Installing an agent runtime on a node is the operator's choice; M8 is the addressing, not the runtime. |
| M8-D6 | The **short form is `<relay>+<node>`** (the one token a tool consumes); the **`-J` form keeps `node+`**. | Each reads well where used: the relay is in the target only when there is no `-J` to carry it. |
| M8-D7 | The block installer is **shared**: `ssh tunn.sh ssh-config | sh` serves it to any machine (no `tunn` binary), and `connect` reuses the same generator for nodes. | One block format and one installer; a room owner that is not a node can still get the block, so every role can rely on the short form. |
