# PLAN — tunn.sh (M7, archived)

> **Archived.** M7 shipped: a machine joins a room as a node with a short
> `connect --code` invite — the browser pairing flow, extended to nodes. Kept
> for history. There is no active milestone plan right now;
> [`../M-edge-network.md`](../M-edge-network.md) is a draft, unscheduled
> roadmap.

No backward compatibility (as in M2–M6): the ssh surface is a developing
interface. M7 adds no persisted format — invites are runtime state, like
pairing links.

**M7 in one line:** a new machine joins the room as a node by running one
command with a short **invite code** an admin minted — nobody copies a public
key around. M7 **extends the browser pairing mechanism to nodes** (it adds no
new primitive): the same room-scoped code, the same wait, the same admin
approval — a shell in place of a browser, and a node in place of a device.

```
  admin (room TUI)                         new machine
  ────────────────                         ───────────
  [i] invite  →  code K7QW2-9XM4T
                 ssh tunn.sh connect --code K7QW2-9XM4T --daemon | sh
                                          │
        ┌─────────────────────────────────┘
        │  the server files a pending join:
        ▼  key + fingerprint + hostname
  shows the key, `y` approve
        │
        ▼
  enrolls the key as a node  ────────────►  connect unblocks, prints the
                                            bootstrapper, node comes up
```

---

## 1. Why

Joining a machine today means **copying a public key**: the new box prints it
(`ssh-keygen -y`, `cat ~/.ssh/id_ed25519.pub`), someone carries that line to
the admin, and the admin pastes it into the room TUI (`[1] nodes → a`). That is
fine at a desk and wrong everywhere else:

- **There is nobody at the box.** A cloud VM, a CI runner, a spawned GPU box —
  its only channel is a startup script, and a startup script cannot read a key
  off its own console and hand it to a human.
- **The key is already on the wire.** The join connection *is* an SSH
  connection: the server sees the joining machine's public key at
  authentication. The copy step exists only because nothing authorizes that
  key yet.

An **invite code** is the missing authorization, carried admin → machine
instead of key → admin. It is the "enrollment token" already named in
[`BACKLOG.md`](../BACKLOG.md#spawn-a-node-into-a-room), pulled forward as a
milestone of its own because it is useful without spawning and spawning needs
it.

Invites do **not** change what a node is: a joined node is an ordinary node
(`connect`, `info`, `ssh -J`, `-L`, the agent skill). Only the enrollment step
changes.

---

## 2. Scope

| In M7 | Not in M7 |
| --- | --- |
| A node claim kind on the existing pairing registry | Persisted invites / mint-now-use-later |
| `ssh tunn.sh connect --code <code>` files a pending join and waits | A code-less "approve the pending key" flow (dropped) |
| The TUI invite dialog, shaped like the pairing dialog | Minting from the web app (devices are not admins) |
| Tests: join, approve/deny, single-use, expiry | The spawn orchestration itself (cloud-init, providers) |
| Help / `deniedScript` / docs | Any change to the `tunn` client or the wire protocol |

---

## 3. Extending web pairing to nodes

M7 does **not** add a new enrollment primitive. It **takes the browser
pairing mechanism already built for the web (`internal/pair`, M4) and extends
it to nodes**: same registry, same link, same single-use/TTL/claim/approve
semantics, same TUI dialog. Only the presenter and the approved access change.

Browser pairing is already the whole mechanism: an admin mints a
**room-scoped, single-use, short-TTL secret**; the other side presents it and
**waits**; the admin sees the key and **approves or denies**. An invite is that
same flow with two substitutions:

| | Pairing (M4) | Invite (M7) |
| --- | --- | --- |
| Presenter | a browser over `relay.tunn.sh` | a shell, `ssh tunn.sh connect --code …` |
| Claim | a device key | a **node** key |
| Approved access | `Device` (relay only) | `Node` (node-only, **never** admin/device) |
| Secret | 128-bit, in a URL fragment (never typed) | a short typable **code** |
| Presented form | `app.tunn.sh/pair#t=…` | `ssh tunn.sh connect --code K7QW2-9XM4T \| sh` |

**The secret is the room selector.** That is the answer to "how would the
server find the room" — it doesn't have to: the code the admin minted points
at the room, exactly as a pairing link does. Properties are pairing's, with one
added bound:

- **Room-scoped · admin-minted · single-use · short-TTL** — as pairing.
- **Node-only.** An invite can never grant admin or device, so a leaked code
  can at worst file a pending join the admin denies — not take over a room.
- **Approved by a human.** The admin sees the joining key's fingerprint (and
  hostname once its tunnel is up) before allowing it, same as "check the page
  shows the same key."

**Format.** 10 characters of Crockford base32 (no `I`/`L`/`O`/`U`) = 50 bits,
shown grouped `K7QW2-9XM4T`; input is case-insensitive and ignores dashes and
spaces. Unlike a pairing link it must be **typed**, so it has to be short; 50
bits plus single-use, a short TTL, and the `y` approval is plenty.

---

## 4. Flow — `connect --code`

`ssh tunn.sh connect --code <code> | sh` authenticates with the node's ssh
key, so the server already has the key when the command runs:

```
key := sessionKey(sess)
_, mem, ok := Store.Lookup(key)
if ok && mem.Node       → print the normal bootstrapper          (unchanged)
if mem exists, !Node    → denied (a device/admin key is not a node)
if opts.code != ""    → Pair.Claim(ctx, code, Claim{Key, Fingerprint}, …)
                            waits for the admin; on approve:
                            Mesh.Enroll(room, key) → print the bootstrapper
                            on deny/expire/session-gone → the invite error script
otherwise               → deniedScript
```

- `--code` is parsed in `parseConnectArgs` and is **server-only**: it is
  *not* forwarded into the bootstrap script (the `tunn` client has no such
  flag). Only `--daemon` / `--shell` forward, as today.
- **The join waits.** Like a browser waiting on its pairing link, `connect`
  blocks until the admin decides (tied to the SSH session's context, so
  hanging up cancels it), then prints the bootstrapper. The invite is consumed
  on the decision — a deny/expiry leaves the room unchanged.
- **Idempotent re-runs.** If the key is already a node of the room the invite
  is ignored, so a retried `connect` does not burn a code.
- **Key already in another room** (`ErrKeyTaken`) makes the approve fail with
  a clear message; the invite is single-use, so the admin mints a fresh one.
- `deniedScript` grows a line advertising the invite path, so it stays the
  place a refused machine learns how to join.

---

## 5. Implementation — extend `internal/pair`

`pair` already has `Registry`, `Link`, `Claim`, `Approve`, `Deny`, `Cancel`,
single-use, TTL, and the `ctx`-canceled waiting. M7 adds a claim **kind** so
one registry serves both:

- `Claim`/`Link` carry `Kind` (`device` | `node`); the waiting, single-use and
  TTL logic is unchanged.
- The TUI's pairing dialog becomes the node/invite dialog too (same `link`,
  `Pending`, `y`/`n`), with node copy and a `Mesh.Enroll` on approve.
- `internal/web` claims only `device` links; the ssh `connect` claims only
  `node` links, so the two never cross.

No `Room`/`Store` change, no new persisted file — the invite lives and dies
with the admin's TUI session, like a pairing link (`Cancel` on dialog close).
`Mesh.Enroll(roomID, key)` is the thin store call: `AddMember(key, "",
Access{Node: true})` + `syncKeys` + `bump`, with an auto name that the first
tunnel then resolves from the hostname.

---

## 6. Surfaces

**TUI — the one surface, mirroring pairing.** `i` on the nodes tab opens the
invite dialog: the code, the exact join command, a countdown, and — once a
machine connects — the claimed key's fingerprint with `y` approve / `n` deny.
Closing the dialog cancels the link (revocation is closing it, as with
pairing). Same shape as `pairView`, so there is one dialog idiom.

There is deliberately **no `ssh tunn.sh invite`**. A one-shot command cannot
own a session-scoped link, and making the code outlive the session is exactly
the persisted-invite path this milestone avoids. A startup script still works:
the admin opens the dialog, the box runs the command, the admin approves.

No `tunn` client change and no protocol change: the client never learns the
code.

---

## 7. Phases

### M7.1 — Registry
- [x] Add the `node` claim kind to `internal/pair` (link, claim, approve/deny
      unchanged); tests for a node claim.

### M7.2 — Server
- [x] `parseConnectArgs`: `--code`; keep it out of `bootstrapScript`.
- [x] `cmdConnect`: claim + wait, `Mesh.Enroll` on approve, invite-error script
      otherwise; add the invite line to `deniedScript`.
- [x] `writeHelp` + the `info` empty-state hint.

### M7.3 — TUI
- [x] `i` opens the invite dialog: code + join command + countdown, then the
      pending key with `y`/`n`; reuse the pairing dialog rendering.

### M7.4 — e2e + docs
- [x] e2e: a fresh key joins with a code and connects; approve/deny; the code
      is single-use; an expired/unknown code is refused; a non-admin cannot
      mint.
- [x] Docs: `writeHelp`, and point the BACKLOG enrollment-token bullet here.

---

## 8. Open questions

1. **Code length.** `XXXXX-XXXXX` (50 bits) vs a shorter `XXXX-XXXX` (40 bits)?
   (Leaning 10 chars — one command, still short.)
2. **TTL.** Pairing is 5 minutes; an invite may wait on a cloud box to boot.
   Bump to 10? (Leaning 10 for invites.)
3. **Pre-approve option.** Should the admin be able to mint an invite that
   enrolls on use without the `y` step (for a wholly unattended boot)? It drops
   the fingerprint check, so likely later.
4. **Landing page / skill.** Add the invite command to the landing page, or
   keep the page to the plain `connect` and let `deniedScript` teach it?
   (Leaning keep the page minimal.)

---

## 9. Decisions

| # | Decision | Rationale |
| --- | --- | --- |
| M7-D1 | M7 **extends the web pairing mechanism to nodes** — no new primitive: an invite is the pairing flow for a node, room-scoped, admin-minted, single-use, short-TTL, human-approved, **node-only**. | The mechanism, the safety story and the dialog already exist; only the presenter and the approved access change. |
| M7-D2 | The secret **is** the room selector — the server never has to "find the room". | Same as a pairing link; a global pending pool is ambiguous and abusable, so it is not built. |
| M7-D3 | Carried as **`connect --code <code>`**, which **waits** for the admin and is server-only. | The public key is already on the connection; no new client, protocol, or copy step. |
| M7-D4 | Invites are **session state**, not persisted; the only surface is the TUI dialog. | Identical lifetime to a pairing link; closing the dialog revokes, and no `Room`/`Store` change is needed. |
| M7-D5 | **`deniedScript` advertises the invite path.** | A refused machine is exactly where a joiner needs to learn how to join. |
