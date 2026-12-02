# tunn.sh user guide

Use tunn.sh to SSH into a machine, container, or sandbox. There's no account or
sign-up: your SSH key is your identity.

- [Invite a node](#invite-a-node): add a machine, container, or sandbox running
  Linux (x86-64 or ARM64) or macOS on Apple silicon to your room.
- [Connect to the node](#connect-to-the-node): install the dialer on the same
  supported platforms for the full experience, or use OpenSSH alone via the relay.
- [Run commands and transfer files](#run-commands-and-transfer-files) with your
  usual SSH tools, or [forward a loopback port](#reach-one-port-without-changing-proxy-settings).
- [Open node web apps](#open-node-web-apps-with-tunn-web) in your desktop browser
  with `tunn web`, or [access your room from a browser or iPhone](#access-your-room-from-a-browser-or-iphone).

## Invite a node

The **caller** (the computer you connect from) and the **node** (the machine you
want to reach) each need OpenSSH, an SSH key, and outbound SSH access to
`tunn.sh`. The node also needs `sh` and a supported OS and architecture (see
above). The join command installs `tunn` for the user who runs it; no root needed.
If your node is already online, skip to [Connect to the node](#connect-to-the-node).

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

**Recommended: install the dialer on the caller.** The installer needs OpenSSH,
your room's SSH key, outbound SSH access to `tunn.sh`, and `sh` on Linux (x86-64
or ARM64) or macOS on Apple silicon. In a shell outside the room interface, run
this once:

```sh
ssh tunn.sh ssh-config | sh
```

Look for `tunn.sh: installed the ssh config block`, then open a remote shell:

```sh
ssh tunn.sh+aws-cpu-4
```

Replace `aws-cpu-4` throughout this guide with the room's **NAME** for your
node, not necessarily its hostname. Run `ssh tunn.sh info` to find it. Use the
same caller key you used to open the room. Verify the node's SSH host key before
accepting it. When you get the node's shell, you're connected; type `exit` to
return to the caller.

The dialer automatically selects a connection path: direct QUIC over LAN or WAN
when the network allows it, an eligible in-room peer relay, or the central relay
as a fallback. If the installer can't fetch the dialer, the `tunn.sh+` target
can still work through the central relay.

**Nothing to install:** If your caller OS can't run the dialer or you'd rather
skip installation, use `ssh -J tunn.sh aws-cpu-4` with OpenSSH and the same key.
This connection always uses the central relay.

## Run commands and transfer files

Use the same `tunn.sh+` target with ordinary SSH tools. For `rsync`, install it
on both the caller and the node.

```sh
ssh tunn.sh+aws-cpu-4 'pwd'
scp ./file.txt tunn.sh+aws-cpu-4:~/
rsync -az -e ssh ./project/ tunn.sh+aws-cpu-4:~/project/
```

## Check why a node is offline

On the node, run `tunn status` to see whether the local service is running,
connected, or trying to reconnect. Use `tunn logs` to see its recent logs.
On the caller, run `ssh tunn.sh info` to check which nodes are online and
visible to your key without opening the room interface.

## Reach one port without changing proxy settings

If an app listens on the node's `127.0.0.1:8000`, run this on the caller (with
local port 8000 free):

```sh
ssh -N -L 127.0.0.1:8000:127.0.0.1:8000 tunn.sh+aws-cpu-4
```

For an HTTP app, open `http://127.0.0.1:8000/` on the caller. Stop the forward
with Ctrl+C. SSH forwarding is limited to loopback on the node.

## Open node web apps with `tunn web`

`tunn web` is a local proxy for your desktop browser, not the paired room
client at [app.tunn.sh](https://app.tunn.sh). It needs macOS with a logged-in
desktop session or Linux with a working `systemd --user` session. It isn't
supported on Windows.

On the caller, [install the dialer](#connect-to-the-node) and check that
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

## Access your room from a browser or iPhone

These are room clients for opening a terminal, not the `tunn web` proxy for
node web apps. Neither requires the caller-side dialer setup above.

- **Browser terminal:** In `ssh tunn.sh`, open the **devices** tab, press `a`,
  and choose **browser**. Open the pairing link (or scan the QR code) to pair at
  [app.tunn.sh](https://app.tunn.sh). Check that the key fingerprint on the
  page matches the request, then press `y` in the room interface to approve it.
  Select a node in the browser to open its terminal.
- **iPhone:** In the [iPhone client](../flutter/README.md#physical-iphone), copy
  the public key shown under **Join your room**, have a room admin add it in the
  **devices** tab of `ssh tunn.sh`, then tap **Connect** in the app.
