# The tunn.sh guide

Use tunn.sh to run a build on another machine, copy the results back, or
return to a running terminal session from your phone. The node makes an
outbound connection: you don't need root, a VPN interface, or an inbound
firewall rule. On a computer, the tools you already use — `ssh`, `scp`,
`sftp`, and `rsync` — still work.

## 1. Create a room and add a node

A **room** groups the devices and nodes you authorize. A **device** is what
you use to access the room, whether through SSH on your computer or the
tunn.sh app on your phone. A **node** is a machine, container, or sandbox
you want to reach; it runs the tunn daemon under a local OS user. Your SSH
key selects your room. There's no separate account or password.

1. On your computer, run `ssh tunn.sh` from a terminal. If the key isn't in a
   room yet, this creates a room and adds your computer as its first device.
2. In the room UI, select **[1] nodes**, then press **i** for an invite. Copy the
   generated command and run it **on the machine you want to reach**:

   ```sh
   ssh tunn.sh connect --code <code> | sh
   ```

3. Keep the invite dialog open. Check the incoming key fingerprint and approve
   the request. Each code is single-use and expires after 10 minutes.
4. Back on your computer, run `ssh tunn.sh info` to find the node name and see
   whether it's online.

If you already have the node's public key, use **[1] nodes → a** to authorize
it, then run `ssh tunn.sh connect | sh` on the node. Paste only the public key,
never the private key.

`connect` runs a bootstrap script from the relay. It downloads the tunn client,
sets up the managed SSH config, and installs a user service where available.
You can inspect the script before piping it to `sh`.

When run from a terminal, `connect` shows an arrow-key menu for what to launch
on interactive logins. Choose an installed multiplexer — **tmux**, **herdr**,
or **Zellij** — to create a session on the first login and reattach on later
logins. Choose your regular shell if you don't need that. Without a terminal,
the installer defaults to the login shell.

For a disposable container, detached mode survives logout, **not** a container
restart. Use the startup command printed by the installer in your entrypoint,
or use `connect --foreground` in the bootstrap command when a supervisor should
own the process.

## 2. Choose how to connect

**Recommended: install the dialer on the computer you're connecting from.**
Replace `builder` with the name shown by `ssh tunn.sh info`.

```sh
ssh tunn.sh ssh-config | sh
ssh tunn.sh+builder
```

The dialer tries direct QUIC on your LAN or over the internet using UDP hole
punching, so machines behind NAT can often connect without sending traffic
through the central relay. If a direct path isn't available, it can use another
reachable node in the room as a relay or fall back to the central relay. The
inner SSH session is encrypted end to end on every route. See
[How It Works](../README.md#how-it-works) for the transport details.

The installer writes a managed block to `~/.ssh/config`; it does not enroll
this computer as a node.

**No installation needed: use OpenSSH with `-J`.**

```sh
ssh -J tunn.sh node+builder
```

This always uses the central relay. `ssh -J tunn.sh builder` also works;
`node+builder` is useful if your local SSH config already defines `Host builder`.
If you want the short hostname but can't run the dialer, install the
relay-only config instead: `ssh tunn.sh ssh-config --dial=false | sh`.

## 3. Use the SSH tools you already know

`tunn.sh+builder` works like a regular SSH host. Use your existing commands,
scripts, and SSH-based tools with the same syntax — just swap in the node's
hostname. tunn.sh handles how the connection gets there.

### Pick up where you left off

If you chose a multiplexer during setup, `ssh tunn.sh+builder` opens or
reattaches to its session automatically. Work inside that session keeps
running if your SSH connection drops. Explicit commands like
`ssh tunn.sh+builder 'pwd'` still run outside the multiplexer.

## 4. Continue from your phone

TBD — TestFlight link to come.

## 5. Use tunn.sh with a coding agent

After you set up the dialer and connect to a node, tunn.sh automatically
installs the skill at `~/.agents/skills/tunn/SKILL.md`. It shows coding agents
how to discover nodes in your room, run commands on them, and work with files
on another machine using standard SSH tools.

## 6. Manage access

- **Devices** manage the room and can reach every node. Use **[2] devices → a**
  to add a public key or pair the app. The app is a device only, not a node.
- **Nodes** that aren't also devices can't manage the room. They can reach
  only other nodes that are shared with peers.

Invited nodes are shared with peers by default. To let devices reach a node
but block node-only keys, select it under **[1] nodes**, press **e**, and turn
off peer sharing. The node is then marked **isolated**. Remote commands run
as the OS user running the tunn daemon, regardless of the SSH username.

Press **d** on a device or node to revoke its access. If the same key appears
in both tabs, removing it from one leaves its access in the other. A room
must keep at least one device. Press **x** only if you intend to close the
entire room. To take a node offline without revoking access, run
`tunn disconnect` on the node.

## Troubleshoot in this order

| Symptom | What to check |
| --- | --- |
| Missing node or permission denied | Run `ssh -v tunn.sh info` to see which key SSH offers. `ssh tunn.sh info --json` lists the nodes that key can reach. If you're connecting with a node-only key, check that the destination is shared with peers. |
| Invite won't finish | Keep the invite dialog open on the device that created it and approve the claim. Create a fresh code if it expired or was canceled. |
| Node is listed but offline | On the node, run `tunn status` and `tunn logs -n 100` or `tunn logs -f`. Check whether a container restart stopped a detached daemon. |
| Short SSH target doesn't work | Try `ssh -J tunn.sh node+builder` to separate a dialer or SSH config issue from a room or node issue. Check the effective config with `ssh -G tunn.sh+builder`. |
| SSH warns that a host key changed | Verify the node's host key with the operator before updating your known-hosts entry. Don't disable host-key checking. |
| Connection works but isn't direct | On your computer, run `tunn netcheck` and `tunn ping builder` to compare routes. `tunn ping --bw builder` also measures throughput. Symmetric NAT can rule out a direct WAN path; using a relay is expected in that case. |
| `tunn` isn't on `PATH` | Try `~/.cache/tunn.sh/tunn` with the same subcommand. If you installed the dialer and it linked the command into `~/.local/bin`, add that directory to `PATH`. |
