# PLAN — tunn.sh (M12, archived)

> **Archived.** M12 shipped: the two local installers are independent, flat
> server commands — `ssh tunn.sh ssh-config | sh` and `ssh tunn.sh skill | sh` —
> and the **server is the single source of the agent skill**. `connect`
> composes both and re-runs them on upgrade; the client binary no longer
> embeds `SKILL.md`, and a node fetches the skill over the control channel
> (`TypeWelcome.Skill`). The skill prose now holds for any room member, node
> or not. Kept for history.

No backward compatibility (as in every milestone): the ssh surface is a developing
interface. M12 adds no persisted format.

**M12 in one line:** make the two local installers independent server
commands — `ssh tunn.sh ssh-config | sh` and `ssh tunn.sh skill | sh` — with
the **server as the single source of the agent skill**; `connect` composes
them and re-runs them on upgrade, and the client binary **stops embedding**
`SKILL.md`.

```
  today                                   M12
  ─────                                   ───
  ssh-config | sh          (server)       ssh-config | sh        (server)
  skill embedded in client                 skill | sh            (server, new)
   └ installed on handshake                 └ node fetches it in TypeWelcome
  connect = client + block + skill        connect = client + ssh-config + skill
```

---

## 1. Why

Two installers write into the caller's home today, but live in different
places:

| Installer | Writes | Built by |
| --- | --- | --- |
| ssh config block | `~/.ssh/config` (managed block) | `internal/sshconfig` — server `ssh-config`, node `InstallSSHConfig` |
| agent skill | `~/.agents/skills/tunn/SKILL.md` (+ agent links) | `internal/node` — embedded `SKILL.md`, client only |

The skill is **client-embedded** and installed on the node during the
handshake (`internal/node/skill.go` `//go:embed`; `internal/node/node.go`
`installSkill(w.Room)`). That is fine while only nodes want the skill. But a
**coding agent often lives on an admin machine that is not a node** — it has
no `tunn` binary, so the only thing that can hand it the skill is the server.
The moment the server serves the skill, the client's embed becomes a second,
**driftable** copy: the exact hazard the embed comment ("cannot drift from
the client") was written to prevent, now inverted.

So M12 moves the skill's source of truth to the server, and the client fetches
it — the same shape `internal/sshconfig` already has (one format, two writers:
server `Snippet` in sh, node `writeManagedBlock` in Go).

---

## 2. Command surface

Two flat, independent server commands, both printing a POSIX sh program to
pipe to the caller's shell:

```sh
ssh tunn.sh ssh-config | sh   # ~/.ssh/config managed block (no IdentityFile)
ssh tunn.sh skill     | sh   # ~/.agents/skills/tunn/SKILL.md (+ agent links)
```

- **Bare nouns, no `install` namespace.** The `| sh` already carries the
  install semantics; `ssh-config` and `info` are already bare nouns, so
  `skill` is consistent, and `ssh-config` needs no rename. A subcommand layer
  would add the only nested parser in the CLI for no present gain.
- `ssh-config` is unchanged (`internal/server/sshconfig.go`
  `cmdSSHConfig`, `sshconfig.Snippet(host, port, "")` — no identity). Only the
  dispatch/help copy that references it moves to list the two together.
- `skill` is new (`internal/server/skill.go`, `cmdSkill`): resolve the caller's
  key → member → room, substitute `{{room}}`, print
  `internal/skill.Snippet(room)`. An unknown key (not in a room) is refused:
  there is no room for the skill to describe.
- `writeHelp` (`internal/server/server.go`) lists both; the "one-time setup"
  paragraph names both.

---

## 3. One skill, server-served; the client drops the embed

**Shared package `internal/skill`** (new; the pattern of `internal/sshconfig`):

- `SKILL.md` moves from `internal/node/SKILL.md` to `internal/skill/SKILL.md`
  and is `//go:embed`-ed by the **server** binary.
- `Markdown(room string) string` — substitute `{{room}}`.
- `Snippet(room string) string` — the POSIX sh installer: write
  `~/.agents/skills/tunn/SKILL.md`, and link it into an agent that is actually
  installed (`~/.claude/skills/tunn`, `~/.config/opencode/skills/tunn`),
  mirroring `internal/node/skill.go`'s "only touch a present agent" rule.

**The node fetches it over the control channel.** `TypeWelcome`
(`internal/proto`) already carries `Room`, `Name`, `Reachable`, `Build`,
`AuthorizedKeys`; add `Skill string`.

- `internal/mesh/mesh.go` (the welcome send) fills `Skill:
  skill.Markdown(room.ID)`.
- `internal/node/node.go` handshake writes the received `w.Skill` via the
  node's writer, instead of `installSkill(w.Room)`.
- `internal/node/skill.go` loses `//go:embed`/`skillTemplate`; its
  `installSkill(content)` keeps the link logic (write file + per-agent links).
- Upgrade reconnects → the welcome re-sends the skill, so the refresh
  semantics ("every connect") are unchanged; the authority is now the server.

---

## 4. Copy + surfaces

The skill is prose, so its own text changes too: it must hold for a **non-node
admin host** (drop "This machine is one node in a tunn.sh room"), name the flat
commands (`ssh-config` / `skill`), and set `managed-by:` to something that
does not bind one entry point (`tunn.sh`).

| File | Change |
| --- | --- |
| `internal/skill/SKILL.md` (new home) | non-node framing; `ssh-config` / `skill` names; `managed-by: tunn.sh` |
| `internal/skill/skill.go` (new) | `Markdown`, `Snippet`; the moved embed |
| `internal/server/skill.go` (new) | `cmdSkill`: key → room → snippet |
| `internal/server/server.go` | dispatch `case "skill"`; `writeHelp` lists both commands |
| `internal/proto` | `Msg.Skill` on welcome |
| `internal/mesh/mesh.go` | fill `Skill` in the welcome |
| `internal/node/node.go` | handshake writes `w.Skill` |
| `internal/node/skill.go` | drop the embed; `installSkill(content)` writer only |
| `internal/sshconfig/sshconfig.go` | comment + snippet banner reference both commands |
| `internal/mesh/mesh.go` | `ErrBadTarget` copy / `:475` comment name both commands |
| `internal/tui/view.go` | the install rows (ssh-config + skill) |
| `web/site/index.html` | add the skill row next to `ssh-config` |
| `e2e/skill_test.go`, `internal/node/skill_test.go` | install-by-snippet cases; server-served skill for a non-node key |

---

## 5. Scope

| In M12 | Not in M12 |
| --- | --- |
| `ssh tunn.sh ssh-config \| sh` and `ssh tunn.sh skill \| sh` as independent flat commands | An `install` subcommand namespace |
| One skill source (`internal/skill`), server-served to any room member | A second skill variant for nodes vs non-nodes |
| Client drops the `SKILL.md` embed; node fetches via `TypeWelcome.Skill` | Any change to `connect`'s enrollment or the bootstrapper |
| `connect` composes both installers; upgrade re-runs them | Changing what a node's `connect` *is* (still client + block + skill) |
| Copy sweep (help / TUI / landing / skill prose / error strings) | Multi-room ssh config (pre-existing) |

---

## 6. Phases

### M12.1 — Shared skill package
- [ ] Move `SKILL.md` to `internal/skill`; add `Markdown(room)` and
      `Snippet(room)`; rewrite the prose for a non-node host and the flat
      command names.
- [ ] `internal/node/skill.go`: drop the embed; keep write + agent links as a
      writer over received content.

### M12.2 — Server command
- [ ] `internal/server/skill.go` `cmdSkill` (key → member → room; unknown key
      refused); dispatch `case "skill"`.
- [ ] `writeHelp`: list `ssh-config` and `skill` as the two local installers.

### M12.3 — Node fetches over the wire
- [ ] `proto.Msg.Skill`; `mesh` welcome fills it from `internal/skill`.
- [ ] `internal/node` handshake installs the received skill; verify the
      upgrade path refreshes it on reconnect.

### M12.4 — Copy + tests
- [ ] Sweep the surfaces in §4 (help, TUI, landing, error strings, comments).
- [ ] e2e: `ssh tunn.sh skill | sh` on a machine with **no tunn binary**
      installs the skill for a non-node admin key; `ssh-config` unchanged;
      the node's installed skill matches the served one.

---

## 7. Open questions

1. **`skill` snippet escaping.** A markdown body inside a sh heredoc must be
   quoted-delimiter (`<<'EOF'`) and must not contain a line equal to the
   delimiter; pick a delimiter that cannot appear in the skill.
2. **Link semantics in sh.** The Go writer prefers a symlink and falls back to
   a copy; the sh snippet should do the same, and must not create an agent
   directory that was not already present (`internal/node/skill.go`'s rule).

---

## 8. Decisions

| # | Decision | Rationale |
| --- | --- | --- |
| M12-D1 | The two installers are **flat bare nouns**: `ssh-config` and `skill`, no `install` layer. | `\| sh` already says "install"; both are artifacts, like `info`; avoids the only nested parser in the CLI; `ssh-config` needs no rename. |
| M12-D2 | The **server is the single source of the agent skill**; `internal/skill` is the one embed, shared by the served snippet and the node. | An admin machine that hosts a coding agent may not be a node and has no `tunn` binary — only the server can hand it a skill. |
| M12-D3 | The **client drops the `SKILL.md` embed**; the node fetches the skill in `TypeWelcome.Skill`. | With the server authoritative, the client's embed is a driftable second copy — the hazard the embed comment named. Precedent: `internal/sshconfig` (one format, sh + Go writers). |
| M12-D4 | `connect` keeps composing the installers (client + block + skill + daemon); upgrade reruns it. | No new orchestration: `connect --daemon \| sh` on reconnect refreshes every installer, now from one source. |
| M12-D5 | The skill prose is written for **any room member**, node or not. | The skill describes the room and the ssh interface, which are the same from either; "this machine is a node" is false on an admin host. |
