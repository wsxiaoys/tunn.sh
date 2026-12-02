# Open a room node's web app

Try this with an online node you can already SSH to (see
[Quick Start](../README.md#quick-start)). Replace `demo-node` with its room name.
The **node** runs the web app; the **caller** is the computer running your browser.

On the node, run this Python 3 demo server. It serves only a temporary directory, on loopback:

```sh
(
  demo_dir=$(mktemp -d) || exit 1
  trap 'rm -r "$demo_dir"' EXIT
  printf 'Hello from the node!\n' > "$demo_dir/index.html"
  python3 -m http.server 8000 --bind 127.0.0.1 --directory "$demo_dir"
)
```

On the caller, run these commands as your desktop user. Verify the node's host
key when connecting over SSH, then exit that SSH session before enabling the
proxy. `tunn web on` can change your [desktop proxy settings](#proxy-settings-and-cleanup).

```sh
ssh tunn.sh ssh-config | sh
ssh tunn.sh+demo-node
tunn web on
```

Open `http://demo-node.tunn:8000/` in your browser. You should see
**Hello from the node!** If `tunn web on` reports a proxy conflict or no system
PAC support, configure your browser or proxy tool as described below.

## What you need on the caller

- macOS with a logged-in desktop session (launchd), or Linux with a working
  `systemd --user` session. `tunn web` is not supported on Windows.
- OpenSSH and a `tunn` binary with `tunn web` support. The `ssh-config` installer
  sets up `~/.ssh/config` and attempts to install the CLI at `~/.local/bin/tunn`.
  If `tunn` is not found, check that the binary was installed and `~/.local/bin`
  is on your `PATH`.
- An SSH identity that is allowed to reach the node and can authenticate from
  the background service without prompts. The service does not copy your
  terminal's `SSH_AUTH_SOCK`.
- A desktop browser that follows the system proxy settings or can be configured
  with a proxy auto-config (PAC) URL.

`tunn web` is a local CLI proxy for opening web apps with your existing SSH
access. [app.tunn.sh](https://app.tunn.sh) is the separate room client for paired
browsers; pairing there is not needed for `tunn web`.

## Use the app's node name and port

Use `http://<node>.tunn:<port>/`: `<node>` is the single-label name shown in the
room, and `<port>` is the app's port on the **node's loopback**, not the caller
proxy port. Omit the port only for the scheme's usual port (80 for HTTP, 443 for
HTTPS). Use `https://` only if the app serves TLS; the proxy does not provide a
certificate for `<node>.tunn`.

A `.tunn` URL is not a public share link. It is handled by the caller's loopback
proxy, and reaching the app still requires SSH access to the node. You do not
need to bind the app to a public interface.

## Proxy settings and cleanup

`tunn web on` starts a persistent user service on the caller and tries to install
its PAC in the desktop's proxy settings (macOS, GNOME-family Linux desktops, or
KDE Plasma). Apps using that PAC send `*.tunn` traffic through the local proxy
and connect directly to other sites.

Existing proxy settings can cause a conflict. On macOS, free network services
can still be configured even if others report conflicts. On KDE, enabling the
PAC can also overwrite GNOME/GSettings proxy settings if `gsettings` is installed.
If your browser isn't using tunn's PAC, use the printed PAC URL in a browser
that supports it, or add the printed rules to your existing proxy tool.

On the caller, check the `web:` line in `tunn status`. It checks the local proxy,
not whether the browser can reach the app. The exit code follows the local node
service, so read the `web:` line even if the command exits nonzero.

Run `tunn web off` to undo the recorded system PAC settings still pointing at
tunn and to stop and remove the proxy service. On KDE, resetting the KDE setting
can also clear the GSettings mirror. Remove any PAC URL or rules you added
manually; `off` does not remove the SSH config. Stop the demo server with Ctrl+C
on the node.

## If the page doesn't open

- **Browser can't resolve `.tunn`:** Check that the browser is using tunn's PAC or
  your proxy tool's `.tunn` rules. Enter the full URL, including `http://`.
- **Node unreachable or host key verification failed:** Try `ssh tunn.sh+demo-node`
  from the caller. Confirm the node is online and that your key has access.
  Verify the node's host key before accepting it; don't bypass host key checks.
- **App port isn't reachable:** Check that the app is still listening on
  loopback on the node and that the URL uses the app's port.

For one port without changing browser proxy settings, use a local SSH forward
instead. With the demo server running and port 8000 free on the caller, run:

```sh
ssh -N -L 127.0.0.1:8000:127.0.0.1:8000 -J tunn.sh demo-node
```

Open `http://127.0.0.1:8000/` on the caller. Stop the forward with Ctrl+C.

For CLI options, run `tunn web on --help`.
