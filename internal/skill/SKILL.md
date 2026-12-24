---
name: tunn
description: >-
  Reach and operate the other machines in your tunn.sh room from this one.
  When the user asks to run or build something on a remote machine, to read
  or edit files in a directory on another host, or to offload heavy work,
  start with `ssh tunn.sh info` to list the room's nodes, then work on them:
  commands and shells via `ssh <name>.tunn`, files via scp/rsync to the
  same target, a node's loopback service via `-L`. Use also when the user
  names a machine or mentions the room ({{room}}).
metadata:
  managed-by: tunn.sh   # served by the room; refreshed by `install`, `connect`, or `mkdir -p ~/.agents/skills && scp -r skills@tunn.sh:tunn ~/.agents/skills/`
---

# tunn.sh — another machine is just another cwd

You are working with the machines in the tunn.sh room `{{room}}`. They are
reachable over the same `ssh` you already have, whether or not the machine
you run on is itself one of the room's nodes.

## Find the machines

```sh
ssh tunn.sh info
```

`info` lists every node you can reach: its name, platform, a short **note**
of what it is for, and the command to use it. Match the task to a note; when
nothing fits, ask the user which machine to use. The list is live — read it,
never assume it.

## Work on a machine

A node is another shell and another filesystem. Reach it with
`ssh <name>.tunn` in place of a `cd`:

```sh
# run a command in the node's own environment
ssh <name>.tunn '<cmd>'

# a login shell on the node
ssh <name>.tunn

# copy files to or from the node
scp ./file <name>.tunn:~/work/
rsync -az ./dir/ <name>.tunn:~/work/dir/
```

The `<name>.tunn` target resolves through the ssh config block
(`Host *.tunn` → `ProxyCommand` / `ProxyJump tunn.sh`): a node's `connect` installs it, and
on any other machine install it once with `ssh tunn.sh install | sh`. This
skill is served by the room over `skills@tunn.sh`; install or refresh it with
`mkdir -p ~/.agents/skills && scp -r skills@tunn.sh:tunn ~/.agents/skills/`.

## Machine notes (~/.config/tunn.sh/NOTES.md)

Each node can keep local operating notes in `~/.config/tunn.sh/NOTES.md`
(YAML frontmatter `description:` plus a free-form Markdown body).

- **Read on first contact in a session** before running non-trivial work on a
  node:

  ```sh
  ssh <name>.tunn 'cat ~/.config/tunn.sh/NOTES.md 2>/dev/null'
  ```

- **Keep it current as you learn:** when the user teaches you durable
  machine-level practices, environment conventions, or guardrails for a node
  (toolchain paths, GPU/disk layout, service caveats, things not to touch),
  update `~/.config/tunn.sh/NOTES.md` in place on that node.
- **Keep it concise, machine-level, and secret-free:** record reusable host
  knowledge — never put passwords, tokens, API keys, or one-off task logs in
  `NOTES.md`.
- **Preserve the YAML frontmatter `description:`:** the node daemon watches
  `~/.config/tunn.sh/NOTES.md` and syncs only the single-line `description:`
  field (up to 240 chars) to `ssh tunn.sh info`. The Markdown body stays local
  on the node and is never sent to the relay.

  ```markdown
  ---
  description: Linux x86_64 GPU box (RTX 4090) for ML training and Docker builds
  ---

  - Use `/data/work` for large datasets (root partition is small).
  - Activate `conda activate ml` before running training scripts.
  ```

## A node's loopback service

To reach something the node binds on `127.0.0.1`, forward it here and test it
locally (`curl`):

```sh
ssh -N -L <port>:127.0.0.1:<port> <name>.tunn
```

A service the user opens from a phone or another machine is the same thing in
their browser, at `<name>.tunn:<port>`: bind it to loopback (`127.0.0.1`, never
`0.0.0.0`) and their tunn.sh client reaches it with no forwarding.

**A dev server needs the `.tunn` name allowed, so start it that way instead of
letting the user meet `Blocked request. This host ("<name>.tunn") is not
allowed.` first.** A modern dev server refuses a `Host` (or `Origin`) it does
not recognize — its DNS-rebinding guard — and `<name>.tunn` is not `localhost`:

- **Vite** — `server.allowedHosts: ['.tunn']` in `vite.config.*`, or, without
  touching the repo, `__VITE_ADDITIONAL_SERVER_ALLOWED_HOSTS=.tunn` in the
  environment. The leading dot is Vite's subdomain wildcard; `*.tunn` is not one.
- **Astro** — `astro dev --allowed-hosts .tunn` (a comma-separated list, so one
  flag covers every node name; no repo file touched).
- **Next.js** — `allowedDevOrigins: ['*.tunn']` in `next.config.*`. Next matches
  the `Origin` hostname and reads `*` as exactly one label, so the leading-dot
  spelling above does not apply here.
- Anything else — use the tool's own host-allowlist flag; if it has none, bind
  loopback and forward the port (above) rather than exposing the service.

## House rules

- Work under an agreed directory on the node (e.g. `~/work`), not the
  node's `$HOME` root.
- The node is **another environment**: use its shell, `PATH` and toolchain as
  they are.
- **Do not stream large output back.** Redirect to a file on the node and
  `tail`/`grep` it over a second `ssh`.
- Run long jobs with `nohup` (or a session manager) and poll the log.
- Edit a file **in place on the node** — apply a patch or a small script; do
  not copy it here to edit and copy it back.
- **Do not wreck the node.** It is a real machine, not a disposable scratch
  VM — leave state you did not create alone.
