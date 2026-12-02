# tunn.sh user guide

Use tunn.sh to SSH into a machine, container, or sandbox in your room. Your SSH
key is your identity. The **node** is the machine you want to reach; the
**caller** is the computer you connect from. Use OpenSSH and an SSH key on
both machines.

## Invite a node

1. On the caller, run `ssh tunn.sh` in a terminal. If your key is new to
   tunn.sh, this creates a room and makes that key its admin. In the **nodes**
   tab, press `i` to open an invite.
2. On the node, run the join command shown in the dialog (`c` copies it). It
   includes a single-use code and installs `tunn` on the node once approved.
3. Back in the dialog, press `y` to approve the join you started. Wait for the
   node to show as **online** in the **nodes** tab.

Use the name in the **NAME** column for SSH, even if it differs from the
machine's hostname. To list the nodes your SSH key can reach without opening
the interface, run `ssh tunn.sh info`.

## Connect to the node

The examples use `aws-cpu-4`. Replace it with the node name shown in your
room, such as `laptop`.

**Nothing to install.** This connection always goes through the relay:

```sh
ssh -J tunn.sh aws-cpu-4
```

**Install the direct dialer.** On the caller, run the installer once to set up
`tunn` and its managed SSH config, then use the `tunn.sh+` target:

```sh
ssh tunn.sh ssh-config | sh
ssh tunn.sh+aws-cpu-4
```

The dialer can connect directly over QUIC and use a relay when needed. Verify
the node's SSH host key before accepting it with either method.

## Check why a node is offline

On the node, run `tunn status` to see whether the local service is running,
connected, or trying to reconnect. Use `tunn logs` to see its recent logs.
On the caller, check `ssh tunn.sh info` again to confirm the node is online and
visible to your key.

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
