---
name: tunn
description: >-
  Reach and operate the other machines in your tunn.sh room from this one.
  When the user asks to run or build something on a remote machine, to read
  or edit files in a directory on another host, or to offload heavy work,
  start with `ssh tunn.sh info` to list the room's nodes, then work on them:
  commands and shells via `ssh -J tunn.sh node+<name>`, files via scp/rsync
  over the same `-J`, a node's loopback service via `-L`. Use also when the
  user names a machine or mentions the room ({{room}}).
metadata:
  managed-by: tunn connect   # regenerated on connect; do not hand-edit
---

# tunn.sh — another machine is just another cwd

This machine is one node in a tunn.sh room; the other machines are reachable
over the same `ssh` you already have.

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
`ssh -J tunn.sh node+<name>` in place of a `cd`:

```sh
# run a command in the node's own environment
ssh -J tunn.sh node+<name> '<cmd>'

# a login shell on the node
ssh -J tunn.sh node+<name>

# copy files to or from the node
scp -J tunn.sh ./file node+<name>:~/work/
rsync -az -e 'ssh -J tunn.sh' ./dir/ node+<name>:~/work/dir/
```

Use the explicit `node+<name>`: a bare `<name>` can be rewritten by a
`Host <name>` entry in your `~/.ssh/config`.

## A node's loopback service

To reach something the node binds on `127.0.0.1`, forward it here and test it
locally (`curl`):

```sh
ssh -N -L <port>:127.0.0.1:<port> -J tunn.sh node+<name>
```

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
