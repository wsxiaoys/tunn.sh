# tunn.sh user guide

Use tunn.sh to SSH into a machine, container, or sandbox. There's no account or
sign-up: your SSH key is your identity.

Start here if you can already open a terminal on both machines and want to join
your first node as a room admin:

- **Caller:** the computer you connect from. You need OpenSSH and an SSH key;
  you don't need to install `tunn` for your first connection.
- **Node:** the machine you want to reach. The join command needs OpenSSH, an
  SSH key, and `sh` on Linux (x86-64 or ARM64) or an Apple silicon Mac. It
  installs `tunn` for the user who runs it; no root needed.

Both machines need to be able to make an outbound SSH connection to `tunn.sh`.
If your node is already online, skip to [Connect to the node](#connect-to-the-node).

## Invite a node

1. **On the caller**, run `ssh tunn.sh` in a terminal. If your key is new to
   tunn.sh, this creates a room and makes that key its admin. In the **nodes**
   tab, press `i` to open an invite. Leave the dialog open.
2. **In the node's terminal**, paste and run the join command from the dialog
   (`c` copies it on the caller). The command uses a single-use code and waits
   for approval.
3. **Back in the caller's invite dialog**, press `y` when the join request you
   started appears. If the invite expired, press `r` in the dialog and rerun the
   new command on the node.
4. **On the node**, choose your login shell if the installer asks what an SSH
   login should run. Look for `✔ installed`. **On the caller**, wait for the
   node's row to show **online**. If it stays offline, [check the node's
   status](#check-why-a-node-is-offline).

## Connect to the node

On the caller, in a shell outside the room interface, run:

```sh
ssh -J tunn.sh aws-cpu-4
```

Replace `aws-cpu-4` with the room's **NAME** for the node (for example, `laptop`),
not necessarily its hostname. If the room interface isn't open, run
`ssh tunn.sh info` to find the name. Use the same caller key you used to open the
room. Verify the node's SSH host key before accepting it. When you get the
node's shell, you're connected; type `exit` to return to the caller.

This connection always goes through the relay, with nothing to install on the
caller. Once it works, you can [install the direct dialer](#install-the-direct-dialer-optional),
[forward a single port](#reach-one-port-without-changing-proxy-settings), or
[open node web apps](#open-node-web-apps-with-tunn-web).

### Install the direct dialer (optional)

On a caller running Linux (x86-64 or ARM64) or macOS on Apple silicon, run the
installer once to set up `tunn` and its managed SSH config, then use the
`tunn.sh+` target:

```sh
ssh tunn.sh ssh-config | sh
ssh tunn.sh+aws-cpu-4
```

The dialer can connect directly over QUIC and use a relay when needed. Verify
the node's SSH host key before accepting it here, too.

## Check why a node is offline

On the node, run `tunn status` to see whether the local service is running,
connected, or trying to reconnect. Use `tunn logs` to see its recent logs.
On the caller, run `ssh tunn.sh info` to check which nodes are online and
visible to your key without opening the room interface.

## Reach one port without changing proxy settings

If an app listens on the node's `127.0.0.1:8000`, run this on the caller (with
local port 8000 free):

```sh
ssh -N -L 127.0.0.1:8000:127.0.0.1:8000 -J tunn.sh aws-cpu-4
```

For an HTTP app, open `http://127.0.0.1:8000/` on the caller. Stop the forward
with Ctrl+C. SSH forwarding is limited to loopback on the node.

## Open node web apps with `tunn web`

`tunn web` is a local proxy for your desktop browser, not the paired room
client at [app.tunn.sh](https://app.tunn.sh). It needs macOS with a logged-in
desktop session or Linux with a working `systemd --user` session. It isn't
supported on Windows.

On the caller, [install the direct dialer](#connect-to-the-node) and check that
`ssh tunn.sh+aws-cpu-4` works, then exit the SSH session. If `tunn` isn't found,
check that the installer linked it at `~/.local/bin/tunn` and that
`~/.local/bin` is on your `PATH`. The proxy service needs SSH access without
prompts; it doesn't copy your terminal's `SSH_AUTH_SOCK`.

Run `tunn web on` as your desktop user. It starts a persistent user service
and tries to set a proxy auto-config (PAC) URL on macOS, GNOME-family desktops,
and KDE Plasma. Apps using this PAC send `*.tunn` through the local proxy and
connect directly to other sites. On macOS, a conflict on one network service
can leave others configured. On KDE, enabling the PAC can also overwrite
GNOME/GSettings proxy settings if `gsettings` is installed.

If your browser isn't using the PAC, use the printed PAC URL in a browser that
supports it, or add the rules printed when tunn detects a conflict or an
unsupported desktop to your proxy tool.

Open `http://aws-cpu-4.tunn:8000/` for an app listening on the node's loopback
port 8000. Use the app's port, not the proxy's. The URL isn't public and still
requires SSH access. For HTTPS, the app must serve TLS; the proxy doesn't
provide a certificate.

Read the `web:` line of `tunn status` to check the local proxy, not app
reachability. The exit code reflects the local node service, not the web proxy.
Run `tunn web off` to remove the proxy service and undo recorded PAC settings
that still point to tunn. Resetting the KDE setting can also clear the
GSettings mirror. Remove any browser PAC URL or proxy rules you added
manually. Your SSH config stays in place.
