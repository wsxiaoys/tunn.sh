# spikes/tunn-on-ci — a GitHub-hosted runner as a tunn room node, controlled from outside

**The use case, and only this one:** a GitHub-**hosted** CI machine joins a tunn room
as a **node** — with a fixed identity the room already authorizes, so there is no
invite code and no per-run human action — and we then **remote-control it from
outside** with `ssh <node>.tunn`.

Explicitly *not* in scope (settled in chat): the runner as a controller, the runner
jumping into other nodes, or a CI job reaching an in-room dev server. The runner is
only ever the node that gets controlled.

**Verdict: PROVEN on both OSes.** Runs
[49011018244](https://github.com/wsxiaoys/tunn.sh/actions/runs/49011018244) (ubuntu)
and [49011298218](https://github.com/wsxiaoys/tunn.sh/actions/runs/49011298218) (macos);
raw output verbatim in [`probe.md`](probe.md):

| | ubuntu-latest | macos-latest |
|---|---|---|
| joined as | `ci-ubuntu` | `ci-macos` |
| room | `quiet-panda-10` | `quiet-panda-10` |
| NAT / relay | `cone` · `sjc`, rtt 4 ms | `cone` · `sjc`, rtt 48 ms |
| controlled from outside | `ssh ci-ubuntu.tunn` → `runnervm5g69j` / `runner` / `Linux 7.0.0-1020-azure x86_64` | `ssh ci-macos.tunn` → `Darwin 25.6.0 arm64`, macOS 26.7.3 |
| node lifecycle | `offline` the moment the job ended | same |

No self-hosted runner is involved: GitHub-hosted standard runners are free for this
public repo, and each run is a fresh machine that rejoins under the *same* name.

## One-time setup

1. **A room of its own.** The room is created by the first `ssh tunn.sh` from a key
   that is in no room; that key becomes the room's first device and is the
   controller. Keeping CI in a dedicated room means a leaked CI key cannot touch
   anything else — and because `<name>.tunn` resolves *inside the room of the
   authenticating key*, the controller must be a member of this room:

   ```sh
   ssh-keygen -t ed25519 -N '' -C "tunn CI room admin" -f ~/.ssh/tunn-ci-admin
   ssh -tt -i ~/.ssh/tunn-ci-admin -o IdentitiesOnly=yes tunn.sh   # creates the room
   ssh -i ~/.ssh/tunn-ci-admin -o IdentitiesOnly=yes tunn.sh info  # room <name> · you are device-xxxx
   ```

2. **A fixed key per node identity.** The comment must be a single clean token: the
   room derives the node name from the key comment (`internal/store/names.go`
   `DeriveName` → `naming.NormalizeName`), and a comment it cannot normalize yields
   `node-<hash>`.

   ```sh
   ssh-keygen -t ed25519 -N '' -C ci-ubuntu -f ~/.ssh/tunn-ci/ci-ubuntu
   ssh-keygen -t ed25519 -N '' -C ci-macos  -f ~/.ssh/tunn-ci/ci-macos
   ```

3. **Authorize each public half as a node** in the room TUI: `[1] nodes` → `a` →
   paste the *full* public-key line **including its comment** → press Enter.

   Do not Tab into `Name` and type: that field already holds the derived name, so
   typing appends to it and you get `ci-ubuntuci-ubuntu`. Fix a mistake with
   `d revoke` (`y` confirms) and re-add. A node-role key cannot manage the room,
   which is the least-privilege choice — `docs/guide.md` says to enrol a node with a
   node-only key "to bound it".

   | node | public key | fingerprint |
   |---|---|---|
   | `ci-ubuntu` | `ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBWarW5cm24P7YrCAC05BdAsLnBOB084F5SX9uPdFSsL` | `SHA256:e8hDWy3hTbQ9RywcB0upJSJ0n13ytvAhE0OBaI1Szm0` |
   | `ci-macos` | `ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIKYd/F36LMzwHhNNwD0pxmO1SjBGo29gb5oxOTZyD/+O` | `SHA256:dJquQaRxrQyxNbmZbUv63UEneGoZi0GIf6EWgTdFpwU` |

4. **Store the private half as the repository secret** `TUNN_CI_KEY_B64` (base64 of
   the key file). One secret name = one identity per run: swap it if a run must join
   as a particular name, or split it per OS later.

**Why a persisted key needs no invite** — `internal/server/server.go:691` (`cmdConnect`):
a key the room already knows as an ssh device, or one already enrolled as a node,
takes the `opts.code == ""` branch (`server.go:712`) and is handed the bootstrapper
again — that is `ssh tunn.sh connect | sh` with no `--code`. `internal/mesh/members.go:57`
(`Enroll`) keeps an existing member's **name**, so the same key rejoins as the same
node. Invite codes, by contrast, are single-use with a 10-minute TTL
(`docs/security-model.md:142`) and redemption **blocks** until a device approves the
fingerprint in the TUI (`server.go:747`) — a human at join time, every time.

## Run it, and control it

```sh
gh workflow run tunn-probe.yml --ref <branch> -f os=ubuntu-latest -f sleep_seconds=300
```

While the job holds, from the room's controller key:

```sh
# who is in the room
ssh -i ~/.ssh/tunn-ci-admin -o IdentitiesOnly=yes tunn.sh info

# take the node
K=$HOME/.ssh/tunn-ci-admin
ssh -F /dev/null -o BatchMode=yes -i $K -o IdentitiesOnly=yes \
  -o "ProxyCommand=ssh -F /dev/null -o BatchMode=yes -i $K -o IdentitiesOnly=yes -W %h:%p tunn.sh" \
  ci-ubuntu 'hostname; whoami; uname -srm'
```

`-J`/ProxyJump is **not** equivalent: OpenSSH does not forward `-i`/`-o` to the jump
hop, so the hop authenticates with whatever key the controller machine happens to
have (`Permission denied (publickey)` on a machine with its own identity). Hand the
key to the hop explicitly, as above.

Each run's node also presents a **fresh SSH host key** — it lives in the ephemeral
DataDir (`~/.local/share/tunn.sh/host_ed25519`), which a hosted runner throws away —
so a controller that remembers the previous run hits `Host key verification failed`.
`StrictHostKeyChecking=accept-new` is not enough: it accepts a host it has never seen
but refuses a *changed* key. Drop the stale entry before dialling, or persist the
node's DataDir if a stable host key matters:

```sh
ssh-keygen -f ~/.ssh/known_hosts -R ci-ubuntu
```

## Reusing it in another workflow

A job becomes an in-room node in four steps — this is the whole recipe, and it is what
the Android-emulator-on-CI plan leans on:

```yaml
- run: mkdir -p ~/.ssh && chmod 700 ~/.ssh
- run: printf '%s' "$TUNN_CI_KEY_B64" | base64 -d > ~/.ssh/id_ed25519 && chmod 600 ~/.ssh/id_ed25519
  env: { TUNN_CI_KEY_B64: "${{ secrets.TUNN_CI_KEY_B64 }}" }
- run: curl -fsSL https://tunn.sh/install.sh | sh
- run: ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=accept-new tunn.sh connect | sh
- run: sleep 300   # the controller's window
```

The node keeps itself alive through the user service `connect` installs (systemd
`--user` on Linux, launchd on macOS), so the window is the job's lifetime rather than
a process to babysit.

No node runtime state needs to be persisted: the node's SSH host key lives in DataDir
(`~/.local/share/tunn.sh/host_ed25519`, `internal/node/sshd.go`), not in the runtime
StateDir, and losing it only makes clients re-trust the host key — membership and the
node name are room-side and keyed by the SSH identity key.

## Caveats

- **Room scoping**: `<name>.tunn` resolves in the room of the authenticating key, so
  the controller lives in the CI room. That room holds the admin device plus the CI
  nodes, nothing else.
- **One identity, one name**: the name is fixed at first enrolment, so two concurrent
  runs would offer the room the same member twice (last writer wins) — hence
  `concurrency: tunn-probe` with no cancel. Per-run distinct names would require a
  human-minted invite per run; that is a new requirement, not something this harness
  can fix.
- **Ephemeral by construction**: the node disappears with the job; anything that must
  outlive it has to be pushed as an artifact. The node's **SSH host key** is ephemeral
  too (DataDir `~/.local/share/tunn.sh/host_ed25519`), so each run presents a new one —
  the controller must drop the stale `known_hosts` entry (`ssh-keygen -R <node>`) or
  pin nothing; membership and the node *name* are unaffected, they are room-side.
- **Revocation**: select the node in the room TUI → `d revoke`, then authorize a new
  public key. Nothing about a revoked key is cached room-side.
- **Platform facts measured on these runners** (they matter for a node in CI, and for
  anything heavier such as an emulator): both images have passwordless `sudo`; Linux
  has `/dev/net/tun` (`crw-rw-rw-`, so no sudo needed even if a path wanted it) and a
  working `systemd --user` (`/run/user/1001`); macOS has **no** TUN device yet the
  client runs fine; both are **cone NAT** with the relay edge in `sjc`. `/dl/<os>/<arch>`
  serves exactly the sha256 `/install.sh` pins. KVM on `ubuntu-latest` is documented by
  GitHub but was **not** measured here.

## Security lines held

- `workflow_dispatch` **only**, `permissions: contents: read`: on a public repo a fork
  PR executes workflow code, and this workflow carries a room credential. (The one
  non-dispatch entry in the Actions list is the empty run GitHub records for the push
  that first added the file; it has `jobs: []`.)
- `TUNN_CI_KEY_B64` is `::add-mask::`-ed before it is read, and nothing prints a secret
  value: the injected key is reported only by **fingerprint**.
- No measured number in this directory is synthesised — every figure comes from a run
  log linked from `probe.md`.

## What was NOT verified

- Other rooms, other relay regions, Windows runners, more than one image per OS.
- The revoke/re-authorize drill (rotation) was not exercised.
- Which route a node takes under other conditions: the runs' `tunn status` showed
  `direct: cone · udp … (3 candidates)`, but that is one run per image.
- KVM availability (documented by GitHub, unmeasured here) — it belongs to the
  emulator work, not to this harness.

## Files

- `.github/workflows/tunn-probe.yml` — dispatch-only harness (never fork-triggerable).
- `spikes/tunn-on-ci/probe-lib.sh` — the harness itself, sourced by the workflow.
- `spikes/tunn-on-ci/probe.md` — raw evidence, verbatim from the two runs.
