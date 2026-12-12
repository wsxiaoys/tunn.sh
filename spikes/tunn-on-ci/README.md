# spikes/tunn-on-ci — can a GitHub-hosted runner be a tunn room member, and be remote-controlled?

Throwaway spike. It answers one open decision and reports it with real runs:

> Can a GitHub-hosted runner (`ubuntu-latest`, `macos-latest`) reach the tunn
> room, join it as a node, and be driven from the room
> (`ssh <runner>.tunn '<cmd>'`) — and what is the repeatable credential shape,
> given that node invite codes are single-use with a 10-minute TTL?

Artifacts of this PR (all throwaway, expected to be **closed unmerged**):

- `.github/workflows/tunn-probe.yml` — dispatch-only probe workflow;
- `spikes/tunn-on-ci/probe-lib.sh` — the four probe phases it sources;
- `spikes/tunn-on-ci/probe.md` — the raw job-log output, per OS and per probe.

## Verdicts

| probe | what it asks | verdict | why |
| --- | --- | --- | --- |
| **D** | platform facts and fallbacks on both images | **VALIDATED** | every fact measured on both images; see the table below |
| **A** (discriminator) | outbound reach to the room from a runner with **no dialer install** | **PARTIAL** | on both images the relay-only path runs end to end and is refused *only* by room authorization; the room-member half is unrun (no room credential available from this seat) |
| **B** | install + join as a node + inbound remote control | **NOT RUN** | needs a node invite code minted in the room TUI, which this seat cannot open; harness implemented and its door behaviour measured via C |
| **C** | rejoin as the same node with **no new invite** | **PARTIAL** | the mechanism is proven in source and the code-less rejoin executes on **both** images (the relay itself prints the required authorization); the run-to-run "same name, no invite" observation needs an authorized key |

Verdict wording follows the card: A was not a hard failure — the relay is
reachable from both images and the door answers in ~1 s. What is missing is a
room-authorized key, which is a human action in the room TUI (below), not a
property of hosted runners.

## What was measured

Six dispatch-only runs (`probe.md` carries every one of them verbatim):

| phase | runner | run |
| --- | --- | --- |
| D | ubuntu-latest | [49008881031](https://github.com/wsxiaoys/tunn.sh/actions/runs/49008881031) |
| D | macos-latest | [49008890181](https://github.com/wsxiaoys/tunn.sh/actions/runs/49008890181) |
| A | ubuntu-latest | [49010629963](https://github.com/wsxiaoys/tunn.sh/actions/runs/49010629963) |
| A | macos-latest | [49010633225](https://github.com/wsxiaoys/tunn.sh/actions/runs/49010633225) |
| C | ubuntu-latest | [49009003361](https://github.com/wsxiaoys/tunn.sh/actions/runs/49009003361) |
| C | macos-latest | [49009365141](https://github.com/wsxiaoys/tunn.sh/actions/runs/49009365141) |

### D — platform facts, side by side

| fact | ubuntu-latest | macos-latest |
| --- | --- | --- |
| image | `ubuntu-26.04` (runner 2.338.2, Azure **westus2**) | `macos26` 20261207.0551.1, **ARM64** |
| user | `runner` (uid 1001, in `docker`, `systemd-journal`) | `runner` (uid 501, in `admin`) |
| `/dev/net/tun` | present, `crw-rw-rw- root root 10, 200` | absent; `/dev/tun*` absent too |
| `sudo -n true` | works | works (user is in `admin`) |
| user service backend | `systemctl --user is-system-running` → **running**; `XDG_RUNTIME_DIR=/run/user/1001` | `launchctl print gui/501` → present; `systemd` absent, `XDG_RUNTIME_DIR` unset |
| relay TCP `:22` | reachable; unknown key → `permission denied (this key is not in a room)` in ~1 s | identical |
| relay `ssh -J tunn.sh laptop` with an unknown key (naive `-J`, no key on hop) | `runner@tunn.sh: Permission denied (publickey)` | identical |
| relay TCP `:443` | `banner exchange: Connection to 149.248.193.152 port 443: invalid format` | identical |
| `curl https://tunn.sh/install.sh \| sh` | installs `~/.cache/tunn.sh/tunn`, links `~/.local/bin/tunn` (on PATH), writes the managed `~/.ssh/config` block | identical |
| `/dl/<os>/<arch>` vs the sha256 `/install.sh` pins | match, 14,733,472 bytes, binary runs (`tunn linux/amd64 (7717df5b4413)`) | match, 14,032,064 bytes, `tunn darwin/arm64 (7717df5b4413)` |
| `tunn netcheck` (no membership needed) | `nat cone`, hairpin **yes**, relay `tunn.sh` rtt 53 ms region **sjc** | `nat cone`, hairpin **no**, relay rtt 43 ms region **sjc** |
| STUN agreement | all three legs → `20.64.222.162:12352` (cone) | all three legs → `13.105.117.154:37736` (cone) |

Answers to the card's specific D questions:

- **Installer user service on an ephemeral runner.** The *dialer* install writes
  only the managed `~/.ssh/config` block; it registers no user service on either
  image (`no tunn user service registered by the dialer install`). The node's
  user service is installed by `connect`, which phases B/C never reached. On
  Linux the `systemd --user` bus is up and `/run/user/1001` exists, so a
  systemd-user unit is installable in principle; on macOS the `gui/501` launchd
  domain is present. Whether the unit survives a job's own lifetime is not
  observable in a hosted runner *by construction* — the machine is destroyed
  with the job.
- **TUN device.** Not needed to run the client: `tunn version`, `status` and
  `netcheck` all work on macOS with no `/dev/net/tun` at all, and the Ubuntu
  runner's `/dev/net/tun` is world-writable (`crw-rw-rw-`), so no sudo is needed
  even if a path did want it. Nothing observed tries to open a TUN device.
- **`sudo -n true`.** Works on both images (the client does not need it).
- **Direct vs relay.** Measured from inside the runner, without membership:
  both images are **cone NAT** (usable WAN hole-punch candidates) with the
  central relay at region `sjc`. On Linux: hairpin **yes**; on macOS: hairpin
  **no**. Which route a joined *node* would actually end up on is not measurable
  without a membership, because `direct:` / `relay:` live on a running node.
- **Differences between the two OSes.** TUN device presence, hairpin support,
  service backend (`systemd --user` vs `launchd gui/<uid>`), `XDG_RUNTIME_DIR`,
  architecture (`amd64` vs `arm64`), and the `/dl` artifact (14.7 MB vs 14.0 MB).
  Everything protocol-level — the door, the installer, the sha256 pin, the relay
  edge and its region — is identical (both runs landed on `sjc`).
- **`/dl/{os}/{arch}` vs `/install.sh`.** No behavioural difference: `/install.sh`
  fetches the same `/dl` URL and pins exactly the sha256 that `/dl` serves
  (verified byte-for-byte on both images).
- One cosmetic platform fact: on a runner that is **not** a room member the
  installer prints `tunn.sh: warning: could not fetch agent skill: exit status
  255: runner@tunn.sh: Permission denied (publickey)`. The install still
  succeeds; only the agent skill is skipped.

### A — the discriminator

Both runs execute the whole probe against a runner that holds the probe's room
key (`TUNN_CI_KEY_B64`, fingerprint
`SHA256:90loyMQhtIhQJZWqOjN6Wx39kR7H77CNqihrPzHaoRI`, comment `ci-runner`) and
**no dialer** (the runs assert `no tunn binary on PATH` and no `~/.ssh/config`).
Both end at the room door, not at the network:

```console
$ ssh -F /dev/null -o BatchMode=yes ... -o IdentitiesOnly=yes -i <key> tunn.sh info
tunn.sh: permission denied (this key is not in a room)
[exit 1]

$ ssh -F /dev/null -o BatchMode=yes ... -o IdentitiesOnly=yes -i <key> \
    -o "ProxyCommand=ssh -F /dev/null -o BatchMode=yes ... -o IdentitiesOnly=yes -i <key> -W %h:%p tunn.sh" \
    laptop 'hostname; id; uname -srm'
channel 0: open failed: administratively prohibited: permission denied
stdio forwarding failed
Connection closed by UNKNOWN port 65535
[exit 255]

$ ssh -F /dev/null -o BatchMode=yes ... -o IdentitiesOnly=yes -i <key> -W laptop:22 tunn.sh
channel 0: open failed: administratively prohibited: permission denied
stdio forwarding failed
[exit 255]
```

That is the discriminator **answered negatively for a reason that is not the
runner's**: GitHub's NAT is not the obstacle (a cone NAT, `:22` open, the relay
answering in ~1 s), and the relay accepts the key at SSH userauth and refuses
the forward at the application/room layer (`administratively prohibited:
permission denied`). The missing half is room membership; the credential is
genuinely the only thing standing between this and a validated A.

Three corrections / caveats to the card's repro, for the record:

- **OpenSSH `-J` / `ProxyJump` does not forward `-i` or `-o` to the jump hop.**
  It spawns a bare `ssh -F /dev/null -W '[target]:22' tunn.sh`, so on a hosted
  runner whose `~/.ssh` is empty, naive `ssh -F /dev/null -i <key> -J tunn.sh
  laptop` fails at the relay's userauth (`runner@tunn.sh: Permission denied
  (publickey)`) — a harness artifact that masks the room-layer result and would
  still fail even after the key is authorized. The runner must either pass the
  key to the hop explicitly via `ProxyCommand=ssh ... -i <key> -W %h:%p tunn.sh`
  (exercised above alongside raw `-W laptop:22`) or install the key at
  `~/.ssh/id_ed25519`. The naive `-J` form is kept in `probe.md` only to
  document that artifact.
- The card's literal `ssh -J tunn.sh info` is not a wire command: with `-J`,
  OpenSSH parses `info` as the **target host** (it tries to resolve a node named
  `info`), not as a relay-side command. Both forms are exercised in the runs;
  the relay-side command is `ssh tunn.sh info` with no `-J`.
- Relay-only forwarding (`ProxyCommand=ssh ... -W %h:%p tunn.sh` or `-J` when
  the key is in `~/.ssh`) really needs no managed config and no dialer, which is
  what these runs prove from a bare runner.

### The controller side

The controller half of B is `ssh -J tunn.sh <runner-node> '<cmd>'` from this
host. Since no runner ever joined, the mechanism is demonstrated against an
in-room node that does exist (captured in `probe.md`):

```console
$ ssh -F /dev/null -o BatchMode=yes -o IdentitiesOnly=yes -i ~/.ssh/id_ed25519 \
    -J tunn.sh laptop 'hostname; whoami; uname -srm'
Mengs-MBP.local
meng
Darwin 27.0.0 arm64
[exit 0]
```

This host is a room node (`engineer-tunn-sh · room hazy-gecko-59`, relay
`tunn.sh (:22)`, `direct: symmetric · udp :48508`) and needs no dialer to be the
controller: OpenSSH through the relay is enough. Nothing was ever dialled at a
runner.

## The blocker — one action, and it is a human's

This seat cannot mint room material. The room key this host runs as
(`~/.ssh/id_ed25519`, `SHA256:3bybioWI9nOYTennyR+pS2bKkQlyg8Le5eyxZp6OkRE`) has
role **node**, so the room TUI refuses it (verbatim from this host):

```console
$ ssh -tt tunn.sh
tunn.sh: this key is node engineer-tunn-sh, not a device; only a device key
manages the room. Try: ssh tunn.sh connect | sh  or  ssh tunn.sh info
```

(`internal/server/server.go:569`.) Only a **device** key opens the room TUI, and
the TUI is the only way to add a device or to mint a node invite code
(`internal/tui/pair.go`, `cmdInvite`). This is the card's MANUAL line, and it is
real: minting cannot be driven from here, and nothing was faked to look as if it
could.

The probe's own identity is already prepared, so the unblock is a **single TUI
action with no key material to copy around**: the private half is already in the
repository secret `TUNN_CI_KEY_B64` (set by this run). In the room TUI, on the
device that owns the room:

```
[1] nodes → a → paste the public key → name it `ci-runner`   # least-privilege, node-only (recommended)
# or, if the key also needs room-device privileges (TUI / ssh role):
[2] devices → a → paste the public key → name it `ci-runner`
```

```
ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIN4XwghqNFE5Pwq6cbXrPIwgjobKViqzMr2zehzF3kQW ci-runner
SHA256:90loyMQhtIhQJZWqOjN6Wx39kR7H77CNqihrPzHaoRI
```

After that one action, key-reuse joins and outbound reach run unattended — no
human at join time, no expiring code. Dispatch **`phase=C`** for the key-reuse
rejoin (`probe_phase_c` restores `TUNN_CI_KEY_B64` to `~/.ssh/id_ed25519` and
runs `ssh tunn.sh connect | sh` with no invite code; `phase=B` is the
fresh-keygen + `TUNN_CI_INVITE_CODE` invite path):

```sh
gh workflow run tunn-probe.yml --ref spike/tunn-on-ci -f os=ubuntu-latest -f phase=A -f sleep_seconds=0
gh workflow run tunn-probe.yml --ref spike/tunn-on-ci -f os=macos-latest  -f phase=A -f sleep_seconds=0
gh workflow run tunn-probe.yml --ref spike/tunn-on-ci -f os=ubuntu-latest -f phase=C -f sleep_seconds=240
gh workflow run tunn-probe.yml --ref spike/tunn-on-ci -f os=macos-latest  -f phase=C -f sleep_seconds=240
```

**Least-privilege path (`[1] nodes → a`).** Adding the key under `[2] devices →
a` makes it a full room device (`ssh` role: it can open the TUI and manage the
room), which would put a room-owner key in a GitHub secret — a finding to weigh,
not a detail. You do **not** need an expiring invite code or live TUI approval
to avoid that: pre-authorizing the public key directly via **`[1] nodes → a`**
("Press a to add a node's public key directly", `internal/tui/model_test.go:145`,
and printed verbatim by the relay in phase C) enrolls a **node-only** key with
no invite code and no live approval, so `phase=C` (`ssh tunn.sh connect | sh`)
still runs completely unattended without storing a device/owner key in GitHub
Secrets. `docs/guide.md` states the reason to prefer this ("enrol a node with a
node-only key to bound it"). The interactive invite flow (`[1] nodes → i`,
placing the code in `TUNN_CI_INVITE_CODE`, and dispatching `phase=B` while
approving the fingerprint in the TUI) is only needed if you specifically want to
exercise one-time invite redemption.

## The reuse answer (phase C)

**The node identity that must be persisted is the runner's SSH private key —
and that is the whole answer.** With it persisted, no invite code is ever needed
again.

Why the naive "put an invite code in a secret" is wrong, cited:

- `docs/security-model.md:142` — node invite codes are **single-use, 10-minute
  TTL, 10-character** (`XXXXX-XXXXX`).
- `internal/server/server.go:747` (`cmdInvite`) — redeeming a code **blocks**
  until an authorized device approves the fingerprint in the TUI. So even a
  fresh code needs a human present at join time.

Why a persisted key works with no code:

- `internal/server/server.go:691` (`cmdConnect`): a key the room already knows
  as an **ssh device** takes the `mem.Kind == store.KindSSH && opts.code == ""`
  branch (`server.go:712`) and is enrolled as a node, printing the bootstrapper —
  that is `ssh tunn.sh connect | sh` with no `--code`.
- A key already enrolled as a **node** takes the `ok && mem.Node && opts.code ==
  ""` branch and gets the bootstrapper again.
- `internal/mesh/members.go:57` (`Enroll`) — an existing same-room member gains
  `Node` access while **keeping its name**; a brand-new key goes to `AddMember`
  (`members.go:74`), whose name comes from the key comment (`internal/naming`).
  So a persisted key rejoins as the **same node name**.

Exact recipe, once the key is authorized:

- secrets: `TUNN_CI_KEY_B64` (base64 ed25519 private key — the node identity).
  `TUNN_CI_NODE_STATE_B64` (optional tarball restored into DataDir
  `~/.local/share/tunn.sh`) is **not** needed for reuse: the node's SSH host key
  lives at `~/.local/share/tunn.sh/host_ed25519` (`internal/node/sshd.go:806-810`),
  not in the deletable runtime StateDir `~/.local/state/tunn.sh`
  (`internal/node/node.go:45-46`), so persisting a StateDir tarball would not
  prevent host-key churn; losing `host_ed25519` in DataDir only makes clients
  re-trust the node's host key, while membership and the node name are room-side
  and keyed by the SSH identity key.
- steps per run: write the key to `~/.ssh/id_ed25519` (0600) →
  `curl -fsSL https://tunn.sh/install.sh | sh` →
  `ssh tunn.sh connect | sh` → the node is up; hold with a bounded sleep if the
  outside controller needs to dial in.
- cleanup: nothing accumulates per run — the same member reappears. Revoke it
  once when the CI line is retired: `[2] devices → d` on `ci-runner`, and
  `[1] nodes → d` if it shows there too.

Two limits to carry, both from the same mechanism:

1. **One identity means one name.** The name is fixed at first enrollment, so
   two concurrent jobs of this workflow share the member `ci-runner` (the second
   `connect` supersedes the first in the room's view). Serialize with a
   `concurrency:` group, or accept last-writer-wins.
2. **Identity ≠ authorization granularity.** Because the name is the key's, you
   cannot give each CI run a distinct room-visible name without minting a new
   invite per run — i.e. without a human. If per-run node names are ever needed,
   that is a new requirement, not something this probe can fix.

## Security lines held

- `workflow_dispatch` **only**; the workflow cannot be reached by `push`,
  `pull_request`, or a fork, and it declares `permissions: contents: read`.
  (The single non-dispatch entry in the Actions list is the empty run
  [49008811318](https://github.com/wsxiaoys/tunn.sh/actions/runs/49008811318)
  that GitHub records for the push which first added the file — it has
  `jobs: []` and ran nothing.)
- Every secret is `::add-mask::`-ed before it is read, and nothing in the
  workflow or the probe prints a secret value: the injected key is reported
  **only** by fingerprint.
- Nothing is echoed into the repo: the invite-code variable is never printed,
  and no key material is committed. The probe's private keys exist only in the
  repository secret and host-locally under
  `/opt/data/cache/scratch/tunn-ci-keys/`. No node identity is left in the repo,
  and if a persisted identity turns out to be the answer, that is reported here,
  not shipped.
- **Room state created by the probe: none.** No run ever joined the room, so
  there is nothing to clean up yet. After the follow-up runs with an authorized
  key, cleanup is `[2] devices → d` on `ci-runner` and `[1] nodes → d` for the
  same name.
- Existing room members were not touched: `tinybox` was never addressed (only
  `laptop`, which answers to `ssh -J tunn.sh laptop`, was used as the controller
  demo), and no existing member's private key was reused as the runner's
  identity — the probe generated its own.

## What was NOT verified

- **No runner ever joined the room.** Therefore: time from job start to the node
  appearing in `ssh tunn.sh info`, the join's own output, whether the daemon runs
  as a user service on a runner, the reachable window before the job ends, and
  the inbound `ssh <runner-node>.tunn '...'` round trip are all **unmeasured**.
- Phase B's invite flow (minting, claiming, approving) was never executed.
- Phase C's run-to-run observation (same name, no invite, across two jobs) was
  not executed; only its code-less rejoin path was, and it stops at authorization.
- One room (`hazy-gecko-59`), one controller host, one relay edge region (`sjc`),
  one image per OS, one or two runs per phase. Nothing about other rooms, other regions,
  or Windows.
- Whether a joined node's transport ends up `direct:` or `relay:` on a runner —
  `netcheck` says the NAT is cone and hole-punchable on both images, but that is
  a statement about candidates, not about the route a node takes.

## Repro

```sh
# dispatch (branch must be pushed; inputs are visible in the run, so no secret
# ever travels as -f)
gh workflow run tunn-probe.yml --ref spike/tunn-on-ci -f os=ubuntu-latest -f phase=D -f sleep_seconds=0
gh run list --workflow=tunn-probe.yml --branch spike/tunn-on-ci --limit 5
gh run view <run-id> --log

# the same evidence as a file
gh run download <run-id> -n tunn-probe-ubuntu-latest-D-<run-id>

# phase C (or B), while the job holds: from the room node that filed the card
ssh -J tunn.sh <runner-node> 'hostname; whoami; uname -srm'
```
