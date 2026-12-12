# shellcheck shell=sh
# probe-lib.sh — shared helpers and the probe phases for
# .github/workflows/tunn-probe.yml. It is SOURCED by the workflow's run steps
# and is never executed on its own.
#
# Contract: every probe command's output goes BOTH to the job log (stdout) and
# to $EVID, which the workflow uploads as an artifact and prints at the end, so
# the raw evidence lands in the PR rather than in a summary.
#
# No secret value is ever printed: the workflow masks TUNN_CI_KEY_B64 and
# TUNN_CI_INVITE_CODE before this file is sourced, and nothing here echoes them.

set -u

EVID="${EVID:-/tmp/tunn-probe-evidence.md}"
RELAY="${RELAY:-tunn.sh}"
RUNNER_TMP="${RUNNER_TEMP:-/tmp}"
CI_KEY="$RUNNER_TMP/tunn-ci-id_ed25519"
TUNN_BIN="$HOME/.cache/tunn.sh/tunn"

# BatchMode keeps every probe from ever blocking on a password prompt.
SSHOPTS="-o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20"

# ev LABEL CMD...  — run CMD, print the command and its output, append to $EVID.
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

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d' ' -f1
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | cut -d' ' -f1
  fi
}

# write_ci_key — materialize the room member key from the secret. The key is
# injected (never generated) so the probe can test an identity that the room
# already authorizes; it is also the identity phases A and C reuse.
write_ci_key() {
  if [ -z "${TUNN_CI_KEY_B64:-}" ]; then
    ev_note "TUNN_CI_KEY_B64 is NOT set on this repository" \
      "The room-authorized half of this phase cannot run. This is the credential
the probe is blocked on: a room member private key minted for the probe and
authorized in the room TUI ([1] nodes -> a for a node-only key, [2] devices -> a
for a device key, or [1] nodes -> i plus an approval for an invite-based join).
See spikes/tunn-on-ci/README.md."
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

# ── platform facts (phase D, and the prefix of every phase) ────────────────

probe_platform_facts() {
  ev_note "run context" "$(uname -srm) · runner ${RUNNER_OS:-?}/${RUNNER_ARCH:-?} · image ${ImageOS:-?} ${ImageVersion:-} · phase ${PHASE:-?} · sleep ${SLEEP_SECONDS:-0}s · client advertised by the relay will be $(platform_tag)"
  ev "id" id
  ev "/dev/net/tun and /dev/tun* (Linux TUN; macOS has no /dev/tun*)" sh -c 'ls -l /dev/net/tun 2>&1; ls -l /dev/tun* 2>&1; true'
  ev "sudo -n true (passwordless sudo available?)" sudo -n true
  ev "systemd --user (Linux user service)" sh -c 'command -v systemctl >/dev/null 2>&1 && { systemctl --user is-system-running 2>&1 || true; } || echo "no systemctl on PATH"'
  ev "launchd (macOS user service domain)" sh -c 'command -v launchctl >/dev/null 2>&1 && { launchctl print "gui/$(id -u)" 2>&1 | head -3; } || echo "no launchctl on PATH"'
  ev "user linger / XDG_RUNTIME_DIR" sh -c 'echo "XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-<unset>}"; ls -ld "${XDG_RUNTIME_DIR:-/run/user/$(id -u)}" 2>&1; true'
}

# ── phase D: platform facts and fallbacks, no room membership needed ───────

# /dl/<os>/<arch> is the path /install.sh pins a sha256 for; compare the two
# and run the served binary. Done in-shell (not via `sh -c`) so sha256_of is
# callable.
probe_dl_vs_installer() {
  tag=$(platform_tag)
  o=${tag%%/*}
  a=${tag##*/}
  f="$RUNNER_TMP/dl-tunn"
  rc=0
  curl -fsSL --max-time 90 "https://$RELAY/dl/$o/$a" -o "$f" || rc=1
  got=$(sha256_of "$f")
  line=$(curl -fsSL --max-time 25 "https://$RELAY/install.sh" | grep -F "'$tag')" | head -1)
  want=$(printf '%s' "$line" | awk -F'sum=' '{print $2}' | tr -d ' ;')
  same=no
  if [ -n "$got" ] && [ "$got" = "$want" ]; then same=yes; fi
  ev_note "relay /dl/$tag vs the sum /install.sh pins" "curl exit: $rc
bytes:               $(wc -c <"$f" 2>/dev/null | tr -d ' ')
sha256 served:       ${got:-<none>}
sha256 install.sh:   ${want:-<not found>}
match:               $same
install.sh line:     $line"
  if [ "$rc" = 0 ]; then
    ev "the served /dl binary runs" sh -c "chmod +x \"$f\" && \"$f\" version"
  fi
}

probe_phase_d() {
  probe_platform_facts

  ev "relay HTTPS /healthz" curl -fsS --max-time 25 "https://$RELAY/healthz"
  ev "relay HTTPS /install.sh (first 8 lines)" sh -c "curl -fsSL --max-time 25 https://$RELAY/install.sh | head -8"
  ev "no managed ssh config exists yet (what a fresh runner looks like)" sh -c 'ls -l "$HOME/.ssh/config" 2>&1; true'
  # -F /dev/null: exactly OpenSSH with no managed config block, which is the
  # state a hosted runner starts in. Every option the probe relies on is
  # passed explicitly.
  ev "relay TCP :22 accepts an SSH session (throwaway key: expect a room refusal, not a timeout)" sh -c \
    "ssh-keygen -t ed25519 -N '' -C throwaway -f $RUNNER_TMP/throwaway -q; ssh -F /dev/null $SSHOPTS -o IdentitiesOnly=yes -i $RUNNER_TMP/throwaway $RELAY info"
  ev "relay-only jump to an in-room node with a throwaway key (expect publickey refusal)" sh -c \
    "ssh -F /dev/null $SSHOPTS -o IdentitiesOnly=yes -i $RUNNER_TMP/throwaway -J $RELAY laptop 'hostname'"
  ev "raw TCP probe of relay :443 (non-SSH/TLS port, not QUIC; expect banner error)" sh -c \
    "ssh -F /dev/null $SSHOPTS -o IdentitiesOnly=yes -i $RUNNER_TMP/throwaway -p 443 $RELAY info"

  probe_dl_vs_installer

  ev "install the dialer (curl -fsSL https://$RELAY/install.sh | sh)" sh -c \
    "curl -fsSL --max-time 25 https://$RELAY/install.sh | sh"
  ev "tunn version" "$TUNN_BIN" version
  ev "tunn status (installed, not a node)" "$TUNN_BIN" status
  ev "tunn netcheck (NAT class / mapped endpoint / relay RTT, no membership needed)" "$TUNN_BIN" netcheck
  ev "tunn netcheck --json" "$TUNN_BIN" netcheck --json
  ev "dialer on PATH?" sh -c 'command -v tunn || echo "not on PATH; the installer links \$HOME/.local/bin/tunn -> \$HOME/.cache/tunn.sh/tunn"'
  ev "managed ssh block written by the installer" sh -c 'sed -n "1,60p" "$HOME/.ssh/config" 2>&1; true'
  ev "does the dialer install register a user service?" sh -c 'systemctl --user list-units --type=service 2>/dev/null | grep -i tunn || launchctl list 2>/dev/null | grep -i tunn || echo "no tunn user service registered by the dialer install (a dialer is not a node)"'
}

# ── phase A: outbound reach to the room with NO dialer install ─────────────

probe_phase_a() {
  probe_platform_facts

  # Deliberately no installer on this path: phase A is OpenSSH-only, the
  # relay-only route the guide advertises as `ssh -J tunn.sh <node>`.
  ev "no dialer present on this runner?" sh -c 'command -v tunn || echo "no tunn binary on PATH (phase A installs nothing)"; ls "$HOME/.cache/tunn.sh/tunn" 2>&1 || true'
  ev "no managed ssh config (a fresh runner has none)" sh -c 'ls -l "$HOME/.ssh/config" 2>&1; true'

  write_ci_key || return 0

  # -F /dev/null: OpenSSH's own defaults, no managed block, no ProxyCommand —
  # which is exactly the state of a hosted runner. Every option relied on is
  # passed explicitly.
  ev "room info over the relay, OpenSSH only" \
    ssh -F /dev/null $SSHOPTS -o IdentitiesOnly=yes -i "$CI_KEY" "$RELAY" info
  ev "room info --json over the relay" \
    ssh -F /dev/null $SSHOPTS -o IdentitiesOnly=yes -i "$CI_KEY" "$RELAY" info --json
  ev "relay-only jump to an in-room node with explicit ProxyCommand key (corrected -J path)" \
    ssh -F /dev/null $SSHOPTS -o IdentitiesOnly=yes -i "$CI_KEY" \
      -o "ProxyCommand=ssh -F /dev/null $SSHOPTS -o IdentitiesOnly=yes -i $CI_KEY -W %h:%p $RELAY" \
      laptop 'hostname; id; uname -srm'
  ev "raw single-hop relay forward (-W laptop:22) with explicit key" \
    ssh -F /dev/null $SSHOPTS -o IdentitiesOnly=yes -i "$CI_KEY" -W laptop:22 "$RELAY"
  ev_note "naive \`-J\` on a bare runner is a harness artifact" \
    "OpenSSH \`-J\` / ProxyJump does NOT forward \`-i\` or \`-o\` to the jump hop;
it spawns a bare \`ssh -F /dev/null -W '[target]:22' tunn.sh\`. On a hosted
runner with an empty \`~/.ssh\`, the hop offers no identity and fails at the
relay's userauth (\`Permission denied (publickey)\`), masking the room-layer
result. The ProxyCommand and \`-W\` commands above hand the key to the hop
explicitly; the naive \`-J\` form is kept below only to document that artifact."
  ev "naive -J path (harness artifact: fails at jump-hop userauth, not at the room)" \
    ssh -F /dev/null $SSHOPTS -o IdentitiesOnly=yes -i "$CI_KEY" -J "$RELAY" laptop 'hostname; id; uname -srm'
  ev_note "the card's literal command \`ssh -J tunn.sh info\`" \
    "With -J, OpenSSH parses \`info\` as the TARGET host, not as a relay-side
command, so it resolves a node named \`info\`. The relay-side command is
\`ssh tunn.sh info\` (no -J); both forms are exercised above."
  ev "card's literal form, for the record" \
    ssh -F /dev/null $SSHOPTS -o IdentitiesOnly=yes -i "$CI_KEY" -J "$RELAY" info
}

# ── phase B: install, join as a node with a fresh invite, hold for control ─

probe_phase_b() {
  probe_platform_facts

  mkdir -p "$HOME/.ssh" && chmod 700 "$HOME/.ssh"
  ev "generate this runner's own node key (the probe mints its own identity)" \
    ssh-keygen -t ed25519 -N '' -C "${NODE_KEY_COMMENT:-ci-runner}" -f "$HOME/.ssh/id_ed25519"

  ev "install the dialer" sh -c "curl -fsSL --max-time 25 https://$RELAY/install.sh | sh"

  if [ -z "${TUNN_CI_INVITE_CODE:-}" ]; then
    ev_note "TUNN_CI_INVITE_CODE is NOT set on this repository" \
      "Phase B cannot claim an invite. Node invite codes are single-use with a
10-minute TTL (docs/security-model.md), so the code has to be minted in the room
TUI immediately before this job starts; the TUI also has to approve the incoming
fingerprint while the job waits. See spikes/tunn-on-ci/README.md."
    return 0
  fi

  joined_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  ev_note "job start (UTC)" "$joined_at"
  ev "join with the freshly minted invite code (\`ssh tunn.sh connect --code <code> | sh\`)" \
    sh -c "ssh -F /dev/null $SSHOPTS $RELAY connect --code \"\$TUNN_CI_INVITE_CODE\" | sh"
  probe_node_ready
  probe_hold
}

# ── phase C: the reuse question — rejoin with no new invite ───────────────

probe_phase_c() {
  probe_platform_facts

  mkdir -p "$HOME/.ssh" && chmod 700 "$HOME/.ssh"
  if [ -n "${TUNN_CI_NODE_STATE_B64:-}" ]; then
    ev "restore the node data dir (~/.local/share/tunn.sh, host_ed25519) from the secret" sh -c \
      "printf '%s' \"\$TUNN_CI_NODE_STATE_B64\" | base64 --decode >\"$RUNNER_TMP/state.tgz\" 2>/dev/null || printf '%s' \"\$TUNN_CI_NODE_STATE_B64\" | base64 -D >\"$RUNNER_TMP/state.tgz\"; mkdir -p \"\$HOME/.local/share/tunn.sh\"; tar xzf \"$RUNNER_TMP/state.tgz\" -C \"\$HOME/.local/share/tunn.sh\"; ls -l \"\$HOME/.local/share/tunn.sh\""
  else
    ev_note "no node data-dir secret" "TUNN_CI_NODE_STATE_B64 is unset: only the key identity is being restored."
  fi

  write_ci_key || return 0
  install -m 600 "$CI_KEY" "$HOME/.ssh/id_ed25519"
  ev "restored identity fingerprint" ssh-keygen -lf "$HOME/.ssh/id_ed25519"

  ev "install the dialer" sh -c "curl -fsSL --max-time 25 https://$RELAY/install.sh | sh"
  ev "rejoin WITHOUT a code (\`ssh tunn.sh connect | sh\`: a machine the room already authorized)" \
    sh -c "ssh -F /dev/null $SSHOPTS $RELAY connect | sh"
  probe_node_ready
  probe_hold
}

# node identity / transport after a successful (or attempted) join
probe_node_ready() {
  ev "tunn status on the runner" "$TUNN_BIN" status
  ev "tunn status --json" "$TUNN_BIN" status --json
  ev "tunn netcheck from inside the runner (NAT class, mapped endpoint, relay RTT/region)" "$TUNN_BIN" netcheck
  ev "the user service that keeps the node alive" sh -c \
    'systemctl --user status --no-pager 2>&1 | head -12; launchctl list 2>/dev/null | grep -i tunn || true'
  ev "ssh config written by connect" sh -c 'sed -n "1,60p" "$HOME/.ssh/config" 2>&1; true'
  name=$("$TUNN_BIN" status --json 2>/dev/null | sed -n 's/.*"node"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p')
  [ -n "$name" ] || name=$("$TUNN_BIN" status 2>/dev/null | sed -n 's/^ *node: *\([^ ·]*\).*/\1/p')
  ev_note "NODE READY" "node name: ${name:-<could not parse from tunn status>}
the outside controller dials it as \`ssh -J $RELAY ${name:-<name>} 'hostname; whoami; uname -srm'\`"
  if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
    {
      echo "### tunn-probe $PHASE on $RUNNER_OS"
      echo ""
      echo "node ready: \`${name:-<unknown>}\`"
      echo ""
      echo "runner started at \`$(date -u +%Y-%m-%dT%H:%M:%SZ)\` and holds for ${SLEEP_SECONDS:-0}s"
    } >>"$GITHUB_STEP_SUMMARY"
  fi
  echo "::notice title=tunn-probe node ready::${name:-<unknown>}"
}

# keep the runner alive long enough for the outside controller to dial in
probe_hold() {
  secs="${SLEEP_SECONDS:-0}"
  case "$secs" in
    '' | *[!0-9]*) secs=0 ;;
  esac
  if [ "$secs" -le 0 ]; then
    ev_note "hold skipped" "sleep_seconds=$secs: the runner exits immediately after the probe."
    return 0
  fi
  start=$(date -u +%s)
  ev_note "holding the runner for ${secs}s" "started $(date -u +%Y-%m-%dT%H:%M:%SZ)"
  while :; do
    now=$(date -u +%s)
    elapsed=$((now - start))
    [ "$elapsed" -ge "$secs" ] && break
    printf 'tunn-probe: holding %ss/%ss (node up: %s)\n' "$elapsed" "$secs" \
      "$("$TUNN_BIN" status 2>/dev/null | sed -n 's/^ *node: *\([^ ·]*\).*/\1/p')"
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
