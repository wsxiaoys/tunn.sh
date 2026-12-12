# shellcheck shell=sh
# probe-lib.sh — the harness for .github/workflows/tunn-probe.yml. It is SOURCED
# by the workflow's run step and is never executed on its own.
#
# USE CASE (the only one this harness serves): a GitHub-HOSTED runner joins a
# tunn room as a NODE using an identity the room already authorizes — no invite
# code, no per-run human action — and is then remote-controlled from OUTSIDE with
# `ssh <node>.tunn`. The runner is never the controller, and nothing here reaches
# into the room from the runner side.
#
# Contract: every command's output goes BOTH to the job log (stdout) and to
# $EVID, which the workflow uploads as an artifact, so the raw evidence lands with
# the PR rather than in a run summary.
#
# No secret value is ever printed: the workflow masks TUNN_CI_KEY_B64 before this
# file is sourced, and this file echoes nothing but the key's FINGERPRINT.

set -u

EVID="${EVID:-/tmp/tunn-probe-evidence.md}"
RELAY="${RELAY:-tunn.sh}"
RUNNER_TMP="${RUNNER_TEMP:-/tmp}"
CI_KEY="$RUNNER_TMP/tunn-ci-id_ed25519"
TUNN_BIN="$HOME/.cache/tunn.sh/tunn"

# BatchMode keeps every step from ever blocking on a password prompt.
SSHOPTS="-o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20"

# ev LABEL CMD... — run CMD, print the command and its output, append to $EVID.
# The `|| rc=$?` form is deliberate: the workflow's default shell is `bash -e`,
# where `out=$(false)` would abort the step.
ev() {
  label="$1"
  shift
  {
    printf '\n### %s\n\n```console\n$ %s\n' "$label" "$*"
    rc=0
    out=$("$@" 2>&1) || rc=$?
    printf '%s\n[exit %s]\n```\n' "$out" "$rc"
  } | tee -a "$EVID"
  return 0
}

# ev_sh LABEL 'shell text' — ev for pipelines and redirections.
ev_sh() {
  label="$1"
  shift
  ev "$label" sh -c "$*"
}

# ev_note LABEL TEXT — a note that is evidence in its own right.
ev_note() {
  printf '\n### %s\n\n%s\n' "$1" "${2:-}" | tee -a "$EVID"
}

platform_tag() {
  os=$(uname -s | tr 'A-Z' 'a-z')
  case "$(uname -m)" in
    x86_64 | amd64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) arch="" ;;
  esac
  printf '%s/%s' "$os" "$arch"
}

# ── the room identity ──────────────────────────────────────────────────────

# write_ci_key — materialize the node key the room already authorizes, from the
# secret. The key is INJECTED, never generated: that is the whole point of the
# use case (a fixed identity the room authorized once, reused by every run).
write_ci_key() {
  if [ -z "${TUNN_CI_KEY_B64:-}" ]; then
    ev_note "TUNN_CI_KEY_B64 is NOT set on this repository" \
      "Without it the runner has no identity the room knows, so it cannot join.
The secret holds the base64 private half of a key that was authorized as a NODE in
the room TUI ([1] nodes -> a, pasting the public half), e.g. the ci-ubuntu /
ci-macos pair described in spikes/tunn-on-ci/README.md. A node-role key is enough:
it cannot manage the room."
    return 1
  fi
  chmod 700 "$RUNNER_TMP" 2>/dev/null || true
  rc=0
  printf '%s' "$TUNN_CI_KEY_B64" | base64 --decode >"$CI_KEY" 2>/dev/null ||
    printf '%s' "$TUNN_CI_KEY_B64" | base64 -D >"$CI_KEY" 2>/dev/null || rc=1
  if [ "$rc" != 0 ] || [ ! -s "$CI_KEY" ]; then
    ev_note "could not decode TUNN_CI_KEY_B64" "The secret is present but did not decode as base64."
    return 1
  fi
  chmod 600 "$CI_KEY"
  rm -f "$CI_KEY.pub"
  ev "fingerprint of the injected room key" ssh-keygen -lf "$CI_KEY"
  return 0
}

# node_name — the node's own name, parsed out of `tunn status` once connected.
# A *connected* status is:
#   tunn node: connected (pid N · up Ns)
#     node:    ci-ubuntu · room quiet-panda-10
#   ...
# A node that is not up yet prints `tunn node: stopped` and has no `node:` line,
# which is why the caller polls instead of parsing once.
node_name() {
  name=$("$TUNN_BIN" status --json 2>/dev/null |
    sed -n 's/.*"node"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -1)
  if [ -z "$name" ]; then
    name=$("$TUNN_BIN" status 2>/dev/null | sed -n 's/^ *node: *\([^ ·]*\).*/\1/p' | head -1)
  fi
  printf '%s' "$name"
}

# ── the probe ──────────────────────────────────────────────────────────────

probe_context() {
  ev_note "run context" "$(uname -srm) · runner ${RUNNER_OS:-?}/${RUNNER_ARCH:-?} · image ${ImageOS:-?} ${ImageVersion:-} · sleep ${SLEEP_SECONDS:-0}s · the relay will see this node as $(platform_tag)"
  ev "id" id
  ev "TUN device (Linux has /dev/net/tun; macOS has none)" sh -c 'ls -l /dev/net/tun 2>&1; ls -l /dev/tun* 2>&1; true'
  ev "passwordless sudo?" sudo -n true
  ev "the user service a node runs under (Linux systemd --user / macOS launchd)" sh -c \
    'command -v systemctl >/dev/null 2>&1 && { systemctl --user is-system-running 2>&1 || true; } ; command -v launchctl >/dev/null 2>&1 && { launchctl print "gui/$(id -u)" 2>&1 | head -3; } ; true'
}

# probe_join — install the dialer, join as the pre-authorized node (NO code),
# then hold the runner open so the outside controller has a window to dial in.
probe_join() {
  probe_context

  mkdir -p "$HOME/.ssh" && chmod 700 "$HOME/.ssh"
  write_ci_key || return 0
  install -m 600 "$CI_KEY" "$HOME/.ssh/id_ed25519"
  ev "restored identity fingerprint" ssh-keygen -lf "$HOME/.ssh/id_ed25519"

  ev "the runner has never joined before (fresh machine, managed ssh block absent)" \
    sh -c 'ls -l "$HOME/.ssh/config" 2>&1; true'
  ev "install the dialer (curl -fsSL https://$RELAY/install.sh | sh)" \
    sh -c "curl -fsSL --max-time 25 https://$RELAY/install.sh | sh"

  joined_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  ev_note "joining at (UTC)" "$joined_at"
  # No --code: the room already authorizes this identity, which is the reuse
  # property this use case depends on.
  ev "join as the authorized node, NO invite code (ssh tunn.sh connect | sh)" \
    sh -c "ssh -F /dev/null $SSHOPTS $RELAY connect | sh"

  probe_wait_for_node
  probe_hold
}

# probe_wait_for_node — poll until the node is actually up. `connect` returns
# before the daemon reports connected, so parsing once (right after connect)
# reads `tunn node: stopped` and yields no name.
probe_wait_for_node() {
  deadline=$(( $(date -u +%s) + ${NODE_READY_TIMEOUT:-180} ))
  name=""
  while [ "$(date -u +%s)" -lt "$deadline" ]; do
    name=$(node_name)
    [ -n "$name" ] && break
    sleep 5
  done

  ev "tunn status on the runner" "$TUNN_BIN" status
  ev "tunn netcheck from inside the runner (NAT class, mapped endpoint, relay RTT/region)" \
    "$TUNN_BIN" netcheck
  ev "the user service that keeps the node alive" sh -c \
    'systemctl --user status --no-pager 2>&1 | head -12; launchctl list 2>/dev/null | grep -i tunn || true'
  ev "ssh config written by connect" sh -c 'sed -n "1,60p" "$HOME/.ssh/config" 2>&1; true'

  if [ -z "$name" ]; then
    ev_note "NODE NOT READY" "no \`node:\` line in \`tunn status\` within ${NODE_READY_TIMEOUT:-180}s; the status dump above is the evidence."
    echo "::warning title=tunn-probe node not ready::${RUNNER_OS:-?}"
    return 1
  fi

  ev_note "NODE READY" "node name: $name
the outside controller dials it as

  ssh -F /dev/null -i <room-device-key> -o IdentitiesOnly=yes \\
    -o \"ProxyCommand=ssh -F /dev/null -i <room-device-key> -o IdentitiesOnly=yes -W %h:%p $RELAY\" \\
    $name 'hostname; whoami; uname -srm'

(\`-J\` is NOT the same command: OpenSSH does not forward \`-i\`/\`-o\` to the jump
hop, so on a machine with its own key the hop authenticates as the wrong identity.
The controller also has to be a member of THIS room — \`<name>.tunn\` resolves
inside the room of the authenticating key.)"

  if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
    {
      echo "### tunn-probe node ready on $RUNNER_OS"
      echo ""
      echo "node: \`$name\` (room as seen from the inside below)"
      echo ""
      echo "runner joined at \`$joined_at\` and holds for ${SLEEP_SECONDS:-0}s"
    } >>"$GITHUB_STEP_SUMMARY"
  fi
  echo "::notice title=tunn-probe node ready::$name"
  return 0
}

# probe_hold — keep the runner alive for the outside controller's window.
probe_hold() {
  secs="${SLEEP_SECONDS:-0}"
  case "$secs" in
    '' | *[!0-9]*) secs=0 ;;
  esac
  if [ "$secs" -le 0 ]; then
    ev_note "hold skipped" "sleep_seconds=$secs: the runner exits right after the probe, so the controller has no window."
    return 0
  fi
  start=$(date -u +%s)
  ev_note "holding the runner for ${secs}s" "started $(date -u +%Y-%m-%dT%H:%M:%SZ) — this is the controller's window"
  while :; do
    now=$(date -u +%s)
    elapsed=$((now - start))
    [ "$elapsed" -ge "$secs" ] && break
    printf 'tunn-probe: holding %ss/%ss (node up: %s)\n' "$elapsed" "$secs" "$(node_name)"
    sleep 15
  done
  ev_note "hold finished" "held ${secs}s, ended $(date -u +%Y-%m-%dT%H:%M:%SZ)"
  ev "tunn status at the end of the hold" "$TUNN_BIN" status
}

probe_summary() {
  echo
  echo "===== evidence ($EVID) ====="
  cat "$EVID"
}
