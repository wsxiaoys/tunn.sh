# Containers, Sandboxes, and CI

Headless containers, ephemeral cloud sandboxes, and CI runners typically lack
`systemd --user` or `launchd` and start without an interactive TTY. This guide
covers enrolling them into a `tunn.sh` room as **nodes** you can SSH into.

> **Looking to give a hosted cloud agent outbound SSH access to your machines?**
> This guide is for enrolling a container, sandbox, or CI runner itself as an
> inbound node. If instead you want a hosted coding agent or cloud sandbox to
> connect *outbound* as a caller to your persistent machines, see
> [Connect cloud agents to your room](cloud-agents.md).

## Containers and cloud sandboxes

Use these flags and environment variables to wire `tunn` cleanly into a
container image or startup hook:

- **Non-interactive setup:** pass `--foreground` and `--shell` (or set
  `TUNN_SHELL`) so headless containers skip the interactive shell picker and
  let your entrypoint or supervisor own the process:

  ```sh
  ssh tunn.sh connect --foreground --name <name> --shell bash | sh
  ```

  With an OIDC enrollment token, pass `--oidc <jwt>` alongside `--name`:

  ```sh
  ssh tunn.sh connect --name <name> --oidc <jwt> | sh
  ```

- **Detached mode caveat:** without `systemd --user` or `launchd`, `connect`
  starts a detached daemon that survives shell logout, **not** a container
  restart. Put the startup command printed by the installer (or `connect
  --foreground`) in your container entrypoint.
- **Keep a stable node identity and host key across rebuilds:** persist
  `TUNN_DATA` (default `~/.local/share/tunn.sh`, where `host_ed25519` lives) on
  a mounted volume so recreated containers keep their room enrollment and don't
  trigger `known_hosts` warnings.
- **Custom SSH override (optional):** `tunn` uses `$TUNN_DATA/host_ed25519`
  automatically by default, isolated from `~/.ssh/config`. Only set
  `TUNN_SSH='ssh -i /path/to/key'` if you explicitly want to authenticate with
  a different pre-authorized key:

  ```sh
  ssh -i /path/to/key tunn.sh connect --foreground --shell bash | TUNN_SSH='ssh -i /path/to/key' sh
  ```

- **Opt out of peer relay and Exit Node:** on ephemeral or bandwidth-capped
  containers, set `TUNN_PEER_RELAY=false` (or pass `--peer-relay=false` to
  `tunn connect`) so the container neither relays traffic for other nodes in
  the room nor serves as an Exit Node.
- **Pin the direct UDP listen port:** behind a NAT with static port forwarding
  or DNAT, set `TUNN_DIRECT_PORT=<port>` (or pass `--direct-port <port>` to
  `tunn connect`) to bind a fixed UDP port (`1`–`65535`; `0` or unset picks a
  random ephemeral port). When set, a bind failure exits with an error rather
  than falling back to a random port.

## Ephemeral CI debugging with external OIDC (GitHub Actions)

When the server operator enables external OIDC issuers via `--oidc-issuers` /
`TUNN_OIDC_ISSUERS` (disabled by default; static issuer-to-`jwks_uri` map with a
default **4h** node TTL, max 24h), CI jobs such as GitHub Actions can enroll
restricted, time-bounded debug nodes into your room with zero static secrets:

```sh
# Server operator configuration (example for GitHub Actions):
TUNN_OIDC_ISSUERS='{"https://token.actions.githubusercontent.com":{"jwks_uri":"https://token.actions.githubusercontent.com/.well-known/jwks","required_claims":["repository"],"ttl":"4h"}}'
```

1. **Inspect configured issuers and add a room trust rule** (from a device key):

   ```sh
   # View the room's OIDC trust rules and the server's allowlisted external issuers
   ssh tunn.sh oidc [--json]
   ssh tunn.sh oidc help

   # Trust GitHub Actions tokens minted for a specific repository (repeatable --claim)
   ssh tunn.sh oidc add gh-ci \
     --issuer https://token.actions.githubusercontent.com \
     --claim repository=myorg/myrepo

   # Remove a rule when no longer needed
   ssh tunn.sh oidc rm gh-ci
   ```

2. **Add a failure-triggered debug step to your GitHub Actions workflow** (set a
   repository variable `TUNN_DEBUG_ROOM` to your room ID, e.g. `calm-otter-42`):

   ```yaml
   permissions:
     id-token: write
     contents: read

   steps:
     - name: Join tunn.sh room for live debugging
       if: failure() && vars.TUNN_DEBUG_ROOM != ''
       timeout-minutes: 30
       run: |
         JWT=$(curl -fsSL -H "Authorization: bearer $ACTIONS_ID_TOKEN_REQUEST_TOKEN" \
           "${ACTIONS_ID_TOKEN_REQUEST_URL}&audience=https://tunn.sh/rooms/${{ vars.TUNN_DEBUG_ROOM }}" \
           | jq -r .value)
         ssh -o StrictHostKeyChecking=accept-new tunn.sh connect \
           --oidc "$JWT" --foreground --name "ci-${{ github.run_id }}" | sh
   ```

3. **Connect and clean up early:** the CI runner joins as a **Restricted** node
   named `ci-<run_id>` with a hard expiration (`expires_at`, 4h by default,
   reported in `ssh tunn.sh info --json`). Connect via `ssh ci-<run_id>.tunn`,
   and when you are done debugging, revoke it to let the workflow step exit
   immediately instead of waiting for `timeout-minutes`:

   ```sh
   ssh tunn.sh node revoke ci-<run_id>
   ```
