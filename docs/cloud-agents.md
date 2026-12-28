# Connect cloud agents to your room

Use this flow to give a hosted coding agent or cloud sandbox (such as Codex,
Grok Bot, Duet, or their mobile apps) outbound SSH access to your own machines
in a `tunn.sh` room—without setting up an OAuth app, opening inbound firewall
ports, or exposing private services to the public internet.

## 1. Prompt the agent

Paste this prompt into the agent's chat:

```text
Connect this environment to my tunn.sh room:
1. Check if `~/.ssh/id_ed25519.pub` exists. If not, generate one with `ssh-keygen -t ed25519 -N "" -f ~/.ssh/id_ed25519`.
2. Print the public key and wait for my confirmation after I add it in the `ssh tunn.sh` TUI.
3. Once I confirm, run `curl -fsSL https://tunn.sh/install.sh | TUNN_SSH_443=always sh`, then run `ssh tunn.sh info` to verify the connection.
```

## 2. Authorize the key in `ssh tunn.sh`

When the agent prints its public key, authorize it from your computer:

- **Recommended (no room admin):** add the key as a node via the SSH CLI:

  ```sh
  ssh tunn.sh node add --name <agent-name> --restricted=false --key '<public-key>'
  ```

  (Or omit `--key` to pipe the public key on stdin.) A node-only key can run
  `ssh tunn.sh info` and reach every online node in the room via `<node>.tunn`,
  but **cannot** open the room TUI, add or revoke keys, pair devices, or close
  the room. (It will show as `offline` in the nodes tab because the sandbox
  isn't running `tunn connect`.)
- **Full room access:** if the environment is fully trusted as one of your own
  devices, open `ssh tunn.sh` and add it under **[2] devices → a** instead.

Reply to the agent once the key is added.

## 3. How it works

- **HTTPS `:443` transport (`TUNN_SSH_443=always`):** cloud sandboxes commonly
  block outbound TCP `:22` and route traffic through an HTTP/HTTPS proxy.
  `install.sh` fetches the `tunn` client over HTTPS, persists
  `TUNN_SSH_443=always`, writes `~/.ssh/config.d/tunn.conf` (included from
  `~/.ssh/config`), and installs
  the built-in `tunn` agent skill. Subsequent SSH connections tunnel over
  `:443` WebSocket (honoring `HTTPS_PROXY` / `HTTP_PROXY`) while keeping the
  inner SSH session end-to-end encrypted.
- **What about `connect`?** This same path technically also allows running
  `connect` to enroll the cloud sandbox itself as a node, but that is **rarely
  useful** in practice: hosted agent sandboxes are ephemeral and reset between
  sessions, and the goal here is letting the agent reach *your* persistent
  machines rather than SSHing into the sandbox.

## Revoking access

Press **d** on the agent's key in the `ssh tunn.sh` TUI at any time. Online
nodes immediately close active SSH sessions and resumable sessions owned by
that key. See the [Security & Threat Model](security-model.md) for details.
