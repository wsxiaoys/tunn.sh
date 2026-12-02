# tunn.sh user guide

Use tunn.sh to SSH into a machine, container, or sandbox. There's no account or
sign-up: your SSH key is your identity.

- [Invite a node](#invite-a-node): add a machine, container, or sandbox running
  Linux (x86-64 or ARM64) or macOS on Apple silicon to your room.
- [Connect to the node](#connect-to-the-node): install the dialer on the same
  supported platforms for the full experience, or use OpenSSH alone via the relay.
- [Run commands and transfer files](#run-commands-and-transfer-files) with your
  usual SSH tools, or [forward a loopback port](#reach-one-port-without-changing-proxy-settings).
- [Access your room from a browser or iPhone](#access-your-room-from-a-browser-or-iphone).

## Invite a node

Your computer and the node (the machine you want to reach) each need OpenSSH,
an SSH key, and outbound SSH access to `tunn.sh`. The node also needs `sh` and a
supported OS and architecture (see above). The join command installs `tunn`
for the user who runs it; no root needed. If your node is already online, skip to
[Connect to the node](#connect-to-the-node).

To create your own room, run `ssh tunn.sh` in a terminal on your computer. If
that SSH key isn't already in a room, this creates one and makes the key a room
admin.

1. **In the room interface** (`ssh tunn.sh`), the room admin opens the
   **nodes** tab and presses `i` to open an invite. Leave the dialog open.
2. **On the node**, paste and run the join command from the dialog (`c` copies
   it). The command uses a single-use code and waits for approval.
3. **In the invite dialog**, the room admin presses `y` when your join request
   appears. If the invite expired, press `r` in the dialog and run the new
   command on the node.
4. **On the node**, choose your login shell if the installer asks what an SSH
   login should run. Look for `✔ installed`. **In the room interface**, wait
   for the node's row to show **online**. If it stays offline, [check the node's
   status](#check-why-a-node-is-offline).

## Connect to the node

**Recommended: install the dialer on your computer.** You need OpenSSH, an SSH
key that has access to the node, outbound SSH access to `tunn.sh`, and `sh` on
Linux (x86-64 or ARM64) or macOS on Apple silicon. In a shell on your computer,
run this once:

```sh
ssh tunn.sh ssh-config | sh
```

Look for `tunn.sh: installed the ssh config block`, then open a remote shell:

```sh
ssh tunn.sh+aws-cpu-4
```

Replace `aws-cpu-4` throughout this guide with the node's name in your room,
not necessarily its hostname. Run `ssh tunn.sh info` to find the nodes your
key can reach. Verify the node's SSH host key before accepting it. When you get
the node's shell, you're connected; type `exit` to return to your local shell.

The dialer automatically selects a connection path: direct QUIC over LAN or WAN
when the network allows it, an eligible in-room peer relay, or the central relay
as a fallback. If the installer can't fetch the dialer, the `tunn.sh+` target
can still work through the central relay.

**Nothing to install:** If your computer can't run the dialer or you'd rather
skip installation, use `ssh -J tunn.sh aws-cpu-4` with OpenSSH and the same key.
This connection always uses the central relay.

## Run commands and transfer files

Use the same `tunn.sh+` target with ordinary SSH tools. For `rsync`, install it
on both your computer and the node.

```sh
ssh tunn.sh+aws-cpu-4 'pwd'
scp ./file.txt tunn.sh+aws-cpu-4:~/
rsync -az -e ssh ./project/ tunn.sh+aws-cpu-4:~/project/
```

## Check why a node is offline

On the node, run `tunn status` to see whether the local service is running,
connected, or trying to reconnect. Use `tunn logs` to see its recent logs.
On your computer, run `ssh tunn.sh info` to see which nodes your key can reach
and whether they're online.

## Reach one port without changing proxy settings

If an app listens on the node's `127.0.0.1:8000`, run this on your computer
(with local port 8000 free):

```sh
ssh -N -L 127.0.0.1:8000:127.0.0.1:8000 tunn.sh+aws-cpu-4
```

For an HTTP app, open `http://127.0.0.1:8000/` on your computer. Stop the forward
with Ctrl+C. SSH forwarding is limited to loopback on the node.

## Access your room from a browser or iPhone

You can open a node's terminal from a browser or iPhone. A room admin adds or
approves the device; you can then connect without installing the desktop dialer.

- **Browser terminal:** In `ssh tunn.sh`, the room admin opens the **devices**
  tab, presses `a`, and chooses **browser**. Open the pairing link (or scan the
  QR code) to pair at [app.tunn.sh](https://app.tunn.sh). The room admin checks
  that the key fingerprint on the page matches the request, then presses `y` in
  the room interface to approve it. Select a node in the browser to open its
  terminal.
- **iPhone:** In the [iPhone client](../flutter/README.md#physical-iphone), copy
  the public key shown under **Join your room**. Have a room admin add it under
  **devices** → `a` → **ssh key** in `ssh tunn.sh`. This gives the iPhone's key
  room admin access. Then tap **Connect** in the app.
