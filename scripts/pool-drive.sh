#!/usr/bin/env bash
# pool-drive.sh — the assertion driver for .github/workflows/android-pool.yml.
#
# It runs on the CI host (not inside the emulator) with `adb` pointed at the
# emulator that runs the app under test, and it decides every assertion from
# MACHINE-READABLE evidence only:
#
#   * the stub dev server's request log (`scripts/pool-stub.py`) — how many
#     document GETs the page took (i.e. whether the WebView was reloaded) and
#     how many sub-resource "beats" it parsed (i.e. whether the returned HTML
#     was actually rendered rather than discarded);
#   * `dumpsys meminfo <app>` — how many WebViews are alive, i.e. whether a
#     hidden preview was destroyed;
#   * the app's own rendered state (`uiautomator dump`, after accessibility is
#     turned on) — whether the preview is on screen, whether it is parked in
#     the floating dock, and whether the app finished enrolling in a room.
#
# Screenshots are supporting artifacts for a human reading the run; no verdict
# is taken from one.
#
# ── the three outcomes, and why all three exist ────────────────────────────
#   ASSERT OK   — the assertion was DRIVEN and the evidence agrees.
#   ASSERT FAIL — the assertion was driven (or driving it broke) and the
#                 evidence disagrees, or a drive that must have happened did
#                 not: a no-op drive is a FAILURE, never a pass.
#   ASSERT N/A  — the assertion cannot be driven in this environment at all,
#                 and the reason is stated with its evidence. `bad` is NOT
#                 used for these (they are not defects in the pool), but they
#                 are counted and printed loudly, because a run that asserted
#                 nothing must never look green.
# A run is green only when it asserted something (`ASSERTED > 0`) and nothing
# FAILED. `mode=probe` asserts nothing on purpose and says so; it can never be
# mistaken for an acceptance run.
#
# ── calibration ────────────────────────────────────────────────────────────
# Everything that depends on the app's layout is a constant in this section.
# Text-based taps go through `tap_text` (uiautomator; Flutter publishes its
# semantics tree once Android accessibility is on, which `semantics_on` turns
# on). The terminal's own text is custom-painted and publishes no semantics, so
# the two taps that land on terminal content (the printed dev-server URL) use
# screen-relative fractions, the same way the spike's driver did.
# Coordinates below were re-measured on a live `pixel_5` (1080x2340) emulator
# in the CI room (run 49029321676's hold window) — see the PR for that session.

set -uo pipefail

NODE_NAME="${NODE_NAME:-ci-android}"
STUB_PORT="${STUB_PORT:-5173}"
STUB_LOG="${STUB_LOG:-/tmp/pool-stub-requests.log}"
APP_ID="${APP_ID:-sh.tunn.app}"
APK="${APK:-/tmp/tunn-debug.apk}"
EVID="${EVID:-/tmp/pool-evidence.md}"
MODE="${MODE:-assert}"
PAIR_TIMEOUT="${PAIR_TIMEOUT:-900}"
HOLD_SECONDS="${HOLD_SECONDS:-0}"
DEV_URL="http://localhost:${STUB_PORT}"
NODE_URL="http://${NODE_NAME}.tunn:${STUB_PORT}"

# Tap targets. Text taps go by semantics label (reliable); the two terminal
# taps use screen percents (`tap_at` does integer arithmetic, so a fraction
# like 0.30 is a hard error).
INPUT_FX="${INPUT_FX:-37}"
INPUT_FY="${INPUT_FY:-88}"
PREVIEW_OPEN_LABEL="${PREVIEW_OPEN_LABEL:-Minimize to floating window}"
PREVIEW_DOCK_LABEL="${PREVIEW_DOCK_LABEL:-Expand floating window}"
PREVIEW_RESTORE_LABEL="${PREVIEW_RESTORE_LABEL:-Restore}"
URL_SHEET_LABEL="${URL_SHEET_LABEL:-Preview}"

FAILURES=0
ASSERTED=0
NOTEST=0
SCREEN_W=0
SCREEN_H=0

# ── evidence plumbing ───────────────────────────────────────────────────────
note() { printf '\n### %s\n\n%s\n' "$1" "${2:-}" | tee -a "$EVID"; }
run() {
  printf '\n```console\n$ %s\n' "$*" | tee -a "$EVID"
  local rc=0
  "$@" 2>&1 | tee -a "$EVID" || rc=$?
  echo '```' | tee -a "$EVID"
  return $rc
}
runq() { run sh -c "$*"; }
ok() { ASSERTED=$((ASSERTED + 1)); printf 'ASSERT OK   %s\n' "$*" | tee -a "$EVID"; }
bad() { FAILURES=$((FAILURES + 1)); printf 'ASSERT FAIL %s\n' "$*" | tee -a "$EVID"; }
na() { NOTEST=$((NOTEST + 1)); printf 'ASSERT N/A  %s — %s\n' "$1" "$2" | tee -a "$EVID"; }
expect_eq() { # label expected actual
  # An empty EXPECTED side means the probe that produces it failed (e.g. the
  # stub died and `doc_gets` returned ""), and `[ "" = "" ]` would then print
  # ASSERT OK for a comparison that pins nothing. Refuse it.
  if [ -z "$2" ]; then
    bad "$1: the expected side is empty — the probe behind it failed, so nothing is pinned"
    return
  fi
  if [ "$2" = "$3" ]; then ok "$1 ($2)"; else bad "$1: expected '$2', got '$3'"; fi
}
expect_gt() { # label floor actual
  if [ "${3:-0}" -gt "$2" ] 2>/dev/null; then ok "$1 ($3 > $2)"; else bad "$1: expected > $2, got '${3:-}'"; fi
}

capture_all() {
  adb logcat -d > /tmp/pool-logcat.txt 2>&1 || true
  adb shell dumpsys meminfo "$APP_ID" > /tmp/pool-dumpsys-meminfo.txt 2>&1 || true
  adb shell dumpsys activity activities > /tmp/pool-dumpsys-activities.txt 2>&1 || true
  adb exec-out uiautomator dump /dev/tty > /tmp/pool-ui-dump.xml 2>&1 || true
}
screenshot() { adb exec-out screencap -p > "/tmp/pool-shot-$1.png" 2>/dev/null || true; }

# ── machine-readable state ───────────────────────────────────────────────────
stub_stats() { curl -sf "http://127.0.0.1:${STUB_PORT}/__stats"; }
stat_num() { # field → integer (empty when the stub is unreachable)
  stub_stats | tr -d ' \n' | grep -o "\"$1\":[0-9]*" | grep -o '[0-9]*' | head -1
}
doc_gets() { stat_num document_gets; }
beats() { stat_num render_beats; }
# The pool narrates every transition on `TunnPool` (TunnBrowserWebView.kt), which
# is the app-side half of "machine-readable evidence": it is what tells a dead
# parked view (the park/release/dead branch) apart from a live one.
plog() { adb logcat -d -s TunnPool:I 2>/dev/null | tr -d '\r' | sed -n 's/.*TunnPool *: *//p'; }
webview_count() {
  # The count is not at the start of the line — `dumpsys meminfo` prints
  # "Death Recipients: 2   WebViews: 1" — so anchoring the match at ^ returned
  # an empty string and every WebViews assertion passed or failed vacuously
  # (run 49026806234: A4 "expected '1', got ''").
  adb shell dumpsys meminfo "$APP_ID" 2>/dev/null | tr -d '\r' \
    | sed -n 's/.*WebViews: *#\? *\([0-9][0-9]*\).*/\1/p' | head -1
}
# The app writes NO prefs file on Android: `find /data /sdcard /storage -name
# prefs.json` is empty even with the app paired and running, so an enrolment
# probe that reads one can never be true (that is what run 49016834538's phase
# 2 did — it timed out against a genuinely enrolled app). Assert on what the app
# itself renders instead: its own Room page, which is machine-readable once
# accessibility is on (Flutter publishes content-desc/bounds into the dump).

# ── UI reading ───────────────────────────────────────────────────────────────
# One uiautomator dump costs seconds of CPU on a software-rendered emulator, so
# it is cached: the poll loops below ask the same question every few seconds,
# and an unthrottled dump storm wedged the AVD's launcher in run 49021407868
# ("Pixel Launcher isn't responding"). Every tap invalidates the cache.
UI_DUMP_AT=0
dump_ui() {
  adb exec-out uiautomator dump /dev/tty 2>/dev/null | tr -d '\r' \
    | sed 's/></>\n</g' > /tmp/ui.xml
  UI_DUMP_AT="$(date +%s)"
  wc -l < /tmp/ui.xml
}
ui_fresh() {
  local now
  now="$(date +%s)"
  if [ $((now - UI_DUMP_AT)) -ge 8 ]; then dump_ui >/dev/null; fi
}
ui_has() { ui_fresh; grep -Fq -- "$1" /tmp/ui.xml; }
ui_tap() { UI_DUMP_AT=0; tap_text "$1" 1; }

# ── UI driving ───────────────────────────────────────────────────────────────
semantics_on() {
  adb shell settings put secure accessibility_enabled 1 || true
  adb shell settings put secure touch_exploration_enabled 0 || true
}
screen_size() {
  local size
  size="$(adb shell wm size 2>/dev/null | tr -d '\r' | sed -n 's/.*: *\([0-9]*\)x\([0-9]*\).*/\1 \2/p' | head -1)"
  SCREEN_W="${size%% *}"
  SCREEN_H="${size##* }"
  [ -n "$SCREEN_W" ] && [ -n "$SCREEN_H" ] || { SCREEN_W=1080; SCREEN_H=2340; }
}
tap_at() { # fx fy — fractions of the screen, in percents to avoid floats
  local x=$((SCREEN_W * $1 / 100)) y=$((SCREEN_H * $2 / 100))
  adb shell input tap "$x" "$y"
}
bounds_of() { # text → "x1 y1 x2 y2"
  grep -F "$1" /tmp/ui.xml | grep -o 'bounds="\[[0-9-]*,[0-9-]*\]\[[0-9-]*,[0-9-]*\]"' \
    | head -1 | grep -o '[0-9-][0-9-]*' | tr '\n' ' '
}
tap_text() { # text [attempts]
  local text="$1" tries="${2:-20}" i=0 b
  while [ "$i" -lt "$tries" ]; do
    dump_ui >/dev/null
    b="$(bounds_of "$text")"
    if [ -n "$b" ]; then
      # shellcheck disable=SC2086
      set -- $b
      echo "tap '$text' at [$1,$2][$3,$4]" | tee -a "$EVID"
      adb shell input tap "$((($1 + $3) / 2))" "$((($2 + $4) / 2))"
      UI_DUMP_AT=0
      return 0
    fi
    sleep 2
    i=$((i + 1))
  done
  echo "could not find '$text' in the UI hierarchy after $tries tries" | tee -a "$EVID"
  return 1
}
wait_for_text() { # text seconds
  local text="$1" secs="${2:-30}" i=0
  while [ "$i" -lt "$secs" ]; do
    if ui_has "$text"; then return 0; fi
    sleep 2
    i=$((i + 2))
  done
  echo "timed out after ${secs}s waiting for '$text' on screen" | tee -a "$EVID"
  return 1
}
type_text() { # `input text` treats a space as a separator and eats the rest of
  # the line: run 49025247799 typed only "echo" out of "echo http://…". Spaces
  # must be sent as %s, and the whole thing must be one argument.
  adb shell input text "$(printf '%s' "$1" | sed -e 's/ /%s/g')"
}
press() { adb shell input keyevent "$1"; }
wait_for() { # seconds label cmd...
  local secs="$1" label="$2"
  shift 2
  local i=0
  while [ "$i" -lt "$secs" ]; do
    if "$@" >/dev/null 2>&1; then return 0; fi
    sleep 1
    i=$((i + 1))
  done
  echo "timed out after ${secs}s waiting for $label" | tee -a "$EVID"
  return 1
}
focus_input_line() { tap_at "$INPUT_FX" "$INPUT_FY"; }
run_in_terminal() { # command text (a plain line for the remote shell)
  focus_input_line
  sleep 2
  type_text "$1"
  sleep 1
  press KEYCODE_ENTER
}

# ── preview state ────────────────────────────────────────────────────────────
# The dev preview overlay publishes these semantics (measured on the live
# emulator): 'Minimize to floating window' while the overlay is on screen; the
# parked item is the dock handle 'Expand floating window: <port> · <node>'.
preview_open() { ui_has "$PREVIEW_OPEN_LABEL"; }
preview_parked() { ui_has "$PREVIEW_DOCK_LABEL"; }
assert_preview_open() { # label
  if preview_open; then ok "$1: the dev preview overlay is on screen ('$PREVIEW_OPEN_LABEL' in the a11y tree)"; else bad "$1: the dev preview overlay is NOT on screen"; fi
}
assert_preview_parked() { # label
  if preview_parked; then ok "$1: the preview is parked in the floating dock ('$PREVIEW_DOCK_LABEL' in the a11y tree)"; else bad "$1: the preview is not parked in the floating dock"; fi
}

# ── phases ───────────────────────────────────────────────────────────────────
phase_boot() {
  note "phase 1 — emulator, app, stub dev server" "$(uname -srm)"
  adb wait-for-device || return 1
  wait_for 420 "sys.boot_completed" sh -c 'test "$(adb shell getprop sys.boot_completed | tr -d "\r")" = "1"' || return 1
  screen_size
  run adb shell getprop ro.build.version.sdk
  note "screen" "${SCREEN_W}x${SCREEN_H}"
  adb shell settings put global window_animation_scale 0 || true
  adb shell settings put global transition_animation_scale 0 || true
  adb shell settings put global animator_duration_scale 0 || true
  semantics_on
  run adb install -r "$APK" || return 1
  : > "$STUB_LOG"
  # The stub dev server is started here rather than typed into the app's
  # terminal so that its log path and lifetime are the driver's; the app's
  # terminal still prints the URL it listens on, which is the real
  # URL-extraction path under test.
  python3 -u "$(dirname "$0")/pool-stub.py" "$STUB_PORT" "$STUB_LOG" \
    > /tmp/pool-stub-stdout.log 2>&1 &
  echo "$!" > /tmp/pool-stub.pid
  wait_for 30 "the stub dev server" curl -sf "http://127.0.0.1:${STUB_PORT}/__probe" || return 1
  note "stub dev server up" "port ${STUB_PORT} · ${DEV_URL} · ${NODE_URL}"
  # Prove the stub can serve the page the WebView will ask for, from the host.
  runq "curl -sS -o /dev/null -w 'host-side document GET: %{http_code}\\n' ${DEV_URL}/__selftest"
  runq "curl -sS ${DEV_URL}/__stats"
  runq "adb shell am force-stop $APP_ID"
  run adb shell am start -n "$APP_ID/.MainActivity"
  sleep 12
  screenshot 00-launch
  # A headless emulator has no device credential, so the app's lock page stops
  # at "Device authentication is not configured. Set a screen lock to keep saved
  # hosts private." — onboarding is unreachable until it is dismissed.
  dismiss_device_auth_gate
  screenshot 00-after-lock-gate
}

# The app-lock page ("Device authentication is not configured. Set a screen lock
# to keep saved hosts private.") is what a headless emulator gets — no device
# credential — and a pairing deep link delivered while it is up is swallowed, so
# it is checked again throughout phase 2, not just once after launch.
GATE_TEXT="${GATE_TEXT:-without auth}"
gate_showing() { ui_has "$GATE_TEXT"; }
tap_gate() {
  ui_tap "$GATE_TEXT" || true
  note "app-lock gate" \
    "tapped 'Continue without auth' — no device credential on the emulator"
  sleep 5
}
dismiss_device_auth_gate() {
  local i=0
  while [ "$i" -lt 8 ]; do
    if gate_showing; then tap_gate; return 0; fi
    sleep 8
    i=$((i + 1))
  done
  note "app-lock gate" \
    "not seen in ${i} probes of 8s (the app went straight to onboarding)"
}

phase_pair() {
  note "phase 2 — the app's room enrolment (driven from outside, see the workflow header)"
  local waited=0
  while [ "$waited" -lt "$PAIR_TIMEOUT" ]; do
    gate_showing && tap_gate
    if enrolled; then
      ok "the app enrolled in a room (its own Room page lists 'you are <device>' and node $NODE_NAME)"
      return 0
    fi
    if [ $((waited % 60)) -eq 0 ]; then
      echo "waiting for enrolment (${waited}s / ${PAIR_TIMEOUT}s); app ui: $(ui_fresh; grep -o 'you are [^"]*' /tmp/ui.xml | head -1)" | tee -a "$EVID"
      screenshot "pair-wait-${waited}"
    fi
    sleep 5
    waited=$((waited + 5))
  done
  bad "the app never enrolled in a room within ${PAIR_TIMEOUT}s (pairing is a documented manual line)"
  return 1
}
enrolled() {
  # "you are <device>" and this node listed on the app's own Room tab.
  if ! ui_has "you are"; then ui_tap "Room" >/dev/null 2>&1 || true; sleep 2; fi
  ui_has "you are" && ui_has "$NODE_NAME"
}

open_terminal_for_node() {
  note "open the terminal for node ${NODE_NAME}" \
    "Room page → tap the node row (this is the app's real path to a shell on the node)"
  # The node row is one tap; the terminal publishes 'Hide input line' in its top
  # bar, which is the stable "a shell is up" signal.
  if ! tap_text "$NODE_NAME" 30; then return 1; fi
  if ! wait_for_text "Hide input line" 90; then return 1; fi
  sleep 4
  screenshot 01-terminal
}

print_dev_url() {
  note "print the dev-server URL in the terminal (the real URL-extraction path)"
  run_in_terminal "echo ${DEV_URL}"
  sleep 8
  screenshot 02-url-printed
}

tap_url_row() {
  # The terminal grid is custom-painted and publishes no nodes, so the printed
  # URL can only be found by probing: tap down the left edge until the link
  # sheet answers. Two traps, both hit by run 49025247799:
  #   * the tap must start BELOW the page header — the terminal's back button
  #     ('Room') sits at y 136-279 on a 1080x2340 screen, i.e. inside the top
  #     12%, so starting at 8% navigated away instead of tapping the URL;
  #   * a tap changes the tree, so the cached uiautomator dump has to be
  #     dropped before asking whether the sheet appeared.
  local y from to
  from=$((SCREEN_H * 13 / 100))
  to=$((SCREEN_H * 60 / 100))
  y=$from
  while [ "$y" -le "$to" ]; do
    adb shell input tap $((SCREEN_W * 10 / 100)) "$y" >/dev/null 2>&1 || true
    UI_DUMP_AT=0
    sleep 1
    if ui_has "$URL_SHEET_LABEL"; then
      note "url row" "tap at x=$((SCREEN_W * 10 / 100)) y=$y opened the link sheet (offers '$URL_SHEET_LABEL')"
      return 0
    fi
    y=$((y + SCREEN_H * 2 / 100))
  done
  return 1
}

open_dev_preview() {
  # path [label] — opens the preview for `path` (default the root) and waits for
  # the overlay to be on screen. Returns non-zero (having called `bad`) when it
  # cannot, so a caller can never continue on a drive that did not happen.
  local path="${1:-/}" label="${2:-the dev preview}"
  note "open $label by tapping the printed URL (row found by probing)"
  if [ "$path" != "/" ]; then
    run_in_terminal "echo ${NODE_URL}${path}"
    sleep 6
  fi
  if ! tap_url_row; then
    bad "$label: no tap down the terminal found the link sheet"
    return 1
  fi
  sleep 3
  screenshot 03-url-sheet
  if ! tap_text "$URL_SHEET_LABEL" 10; then
    bad "$label: the link sheet never offered '$URL_SHEET_LABEL'"
    return 1
  fi
  if ! wait_for_text "$PREVIEW_OPEN_LABEL" 90; then
    bad "$label: the dev preview overlay never appeared after tapping '$URL_SHEET_LABEL'"
    return 1
  fi
  sleep 6
  screenshot 04-dev-preview
}

# Park the preview in the floating dock (the app's own minimize), then confirm
# the overlay really left the screen AND the dock really holds the item — a tap
# that did nothing must not be read as a state transition.
float_preview() { # label
  local label="$1"
  if ! tap_text "$PREVIEW_OPEN_LABEL" 15; then
    bad "$label: could not tap '$PREVIEW_OPEN_LABEL' — the preview is not on screen"
    return 1
  fi
  if ! wait_for_text "$PREVIEW_DOCK_LABEL" 60; then
    bad "$label: after minimizing, the floating dock never showed '$PREVIEW_DOCK_LABEL'"
    return 1
  fi
  if preview_open; then
    bad "$label: the overlay is still on screen after minimizing (the minimize did not take)"
    return 1
  fi
  sleep 3
  return 0
}

restore_preview() { # label
  local label="$1"
  if preview_open; then return 0; fi
  # The dock handle expands into a floating card, and the card's 'Restore …'
  # target brings the preview back full-screen. Both are semantics labels.
  if ! preview_parked; then
    bad "$label: the preview is neither on screen nor in the dock — the parked item is gone"
    return 1
  fi
  tap_text "$PREVIEW_DOCK_LABEL" 6 >/dev/null 2>&1 || true
  sleep 3
  if ui_has "$PREVIEW_RESTORE_LABEL"; then
    tap_text "$PREVIEW_RESTORE_LABEL" 6 >/dev/null 2>&1 || true
  fi
  if ! wait_for_text "$PREVIEW_OPEN_LABEL" 90; then
    bad "$label: restoring from the dock did not bring the dev preview back on screen"
    return 1
  fi
  sleep 6
  return 0
}

a1_minimize_restore() {
  note "assertion 1 — zero reload on minimize/restore (the app backgrounded and restored)"
  local before beats_before after wv_before
  before="$(doc_gets)"
  beats_before="$(beats)"
  expect_eq "A1 document GETs after opening the preview" "1" "$before"
  # The page must have been PARSED, not merely requested: the stub's HTML loads
  # a sub-resource whose fetch is logged as a render beat. Without this a
  # blank/error preview would sail through every "no reload" assertion.
  expect_gt "A1 render beats after opening the preview (the HTML was parsed)" "0" "$beats_before"
  wv_before="$(webview_count)"
  expect_eq "A1 live WebViews with the preview on screen" "1" "$wv_before"
  press KEYCODE_HOME
  sleep 6
  UI_DUMP_AT=0
  # Assert the background really happened. A no-op HOME leaves the overlay in
  # the a11y tree and both counters at 1, which would print OK for a drive that
  # did nothing.
  if preview_open; then
    bad "A1 the dev preview overlay is still on screen after HOME — the app never backgrounded, so the survive-check below proves nothing"
  else
    ok "A1 the app backgrounded (the preview overlay left the a11y tree after HOME)"
  fi
  screenshot 05-backgrounded
  runq "adb shell am start -n $APP_ID/.MainActivity"
  sleep 10
  after="$(doc_gets)"
  assert_preview_open "A1 the app came back to the dev preview after the restore"
  expect_eq "A1 document GETs after minimize → restore" "$before" "$after"
  expect_eq "A1 live WebViews after minimize → restore" "${wv_before:-1}" "$(webview_count)"
  note "A1 caveat" "this drives Android background/foreground. It asserts the preview survives it without a reload; it does NOT itself exercise the pool's park()/acquire() path — assertion 2 (leave/return via the dock) and assertion 6 (a dead parked renderer) do that."
}

a2_node_switch_and_leave_return() {
  note "assertion 2 — zero reload on node switch"
  # A true node switch is impossible in this room: the only node that is ever
  # online during a run is the runner itself. Drive the closest real transition
  # — park the preview in the dock (which is what a node switch does to the
  # preview: `DevPreviewViewPool.markHidden` is called for "route closed /
  # minimize / node switch / Room round-trip") and re-show it — and report the
  # true switch honestly instead of printing OK for a drive that did not happen.
  local online
  online="$(ssh -F /dev/null -o BatchMode=yes -o StrictHostKeyChecking=no \
    -o UserKnownHostsFile=/dev/null -o IdentitiesOnly=yes \
    -i "$HOME/.ssh/id_ed25519" tunn.sh info --json 2>/dev/null \
    | grep -o '"name":"[^"]*","online":[a-z]*' || true)"
  note "room membership (as this run's key sees it)" "${online:-<unavailable>}"
  local before after
  before="$(doc_gets)"
  if float_preview "A2 leave/return"; then
    sleep 4
    screenshot 06-node-switch-parked
    if restore_preview "A2 leave/return"; then
      sleep 6
      screenshot 06b-node-switch-restored
      after="$(doc_gets)"
      expect_eq "A2 document GETs across leave (dock) → return" "$before" "$after"
      assert_preview_open "A2 the preview is on screen again after the return"
    fi
  fi
  na "A2 a genuine terminal node switch" \
     "the room has exactly one online node during a run (this runner, '$NODE_NAME'; the Room page reads '4 nodes · 1 online' and the other three — ci-ubuntu, ci-macos, device-0783 — are offline), so there is nothing to switch to. The pool path a switch exercises (markHidden on a node switch) is the same one the leave/return drive above exercised."
}

a3_tab_switch() {
  note "assertion 3 — zero reload on tab switch"
  # Measured, not assumed: the tab affordance only exists when the terminal
  # session is backed by a muxer, and a plain shell on this node is not.
  local muxer
  muxer="$(adb logcat -d 2>/dev/null | grep -o '"muxer":"[^"]*"' | tail -1 || true)"
  note "the session's muxer, as the app reports it" "${muxer:-<none in logcat>}"
  na "A3 a terminal tab switch" \
     "the terminal has no muxer, so the keyboard bar renders no tab affordance at all: terminal_keyboard_bar_keys.dart:476 returns SizedBox.shrink() when !controller.hasMuxer, and the live a11y dump (even with 'Expand keys') shows no 'Tabs' chip — only Esc/Tab/^C/Ctrl/Alt. The app's own log agrees (state_applied … \"muxer\":\"\"). Tabs need hc/rex/herdr/tuios running on the node (e2e/qaharness/muxer.go), which this room does not run."
}

a4_hidden_not_torn_down() {
  note "assertion 4 — a hidden (not evicted) preview is not destroyed"
  local wv_hidden wv_open doc_before
  doc_before="$(doc_gets)"
  wv_open="$(webview_count)"
  expect_eq "A4 live WebViews with the preview on screen" "1" "$wv_open"
  if ! float_preview "A4 hidden"; then return 1; fi
  sleep 4
  screenshot 07-hidden
  # The precondition is DRIVEN and asserted before the count is read: the
  # overlay is gone (asserted inside float_preview) and the item is parked.
  assert_preview_parked "A4 the preview is hidden but parked"
  wv_hidden="$(webview_count)"
  expect_eq "A4 live WebViews while the preview is hidden (not torn down)" "${wv_open:-1}" "$wv_hidden"
  expect_eq "A4 document GETs while hidden (the WebView was not reloaded)" "$doc_before" "$(doc_gets)"
  if ! restore_preview "A4 hidden"; then return 1; fi
  sleep 4
  screenshot 07b-unhidden
}

a5_cap_and_lru() {
  note "assertion 5 — cap 15 with the LRU executing natively"
  local wv
  wv="$(webview_count)"
  note "live WebViews now" "${wv:-<empty>}"
  na "A5 the 15-view cap and its LRU eviction" \
     "a 15-view park cannot be reached on one node. The dock caps floating items per node at TerminalFloatingController.maxItemsPerNode = 5 (terminal_floating_controller.dart:16), and every preview on a node shares the same host label (\$node.tunn:\$port), so reaching 15 parked views needs ≥3 online nodes × 5 distinct ports. This room has one online node (the runner). The card's own clause applies: reported, not faked — the loop that used to print 'expected 15, got 1' is gone rather than left to fail silently."
}

a6_dead_parked_view() {
  note "assertion 6 — a dead parked renderer is recreated, not re-attached blank"
  # The only sequence that isolates the dead-flag branch from the ordinary
  # hide+reopen path: park → restore (assert no reload) → park again → kill the
  # sandboxed renderer while parked (assert no auto-reload) → restore from the
  # dock (assert a real load happened).
  local before mid after wv dead_lines root_id pids
  before="$(doc_gets)"
  if ! float_preview "A6 park"; then return 1; fi
  if ! restore_preview "A6 restore-before-kill"; then return 1; fi
  mid="$(doc_gets)"
  expect_eq "A6 document GETs across park → restore (the ordinary path, no reload)" "$before" "$mid"
  if ! float_preview "A6 park-before-kill"; then return 1; fi
  sleep 3
  wv="$(webview_count)"
  expect_eq "A6 live WebViews while parked before the kill" "1" "$wv"
  run adb root
  wait_for 60 "adb root" adb wait-for-device
  # `adb root` prints "restarting adbd as root" even when it does NOT take, and
  # a non-root `kill -9` run through `adb shell` silently kills nothing. Prove
  # both the privilege and that a renderer was actually there to kill, so a
  # no-op kill can never be mistaken for the dead-flag branch being skipped.
  root_id="$(adb shell id 2>/dev/null | tr -d '\r')"
  if printf '%s' "$root_id" | grep -q 'uid=0'; then
    ok "A6 the driver really has root on the emulator ($root_id) — SIGKILL can reach the renderer"
  else
    bad "A6 adb root did not take ('$root_id'): the SIGKILL below would silently kill nothing"
  fi
  runq 'adb shell ps -A | grep sandboxed_process || true'
  pids="$(adb shell ps -A 2>/dev/null | tr -d '\r' | grep sandboxed_process | awk '{print $2}')"
  if [ -n "$pids" ]; then
    ok "A6 sandboxed renderer PID(s) present to kill: $(printf '%s' "$pids" | tr '\n' ' ')"
  else
    bad "A6 no sandboxed_process renderer was running to kill — the dead-view branch cannot be reached"
  fi
  # The SAME probe-B technique the spike validated: SIGKILL the sandboxed
  # WebView renderer while the view is parked, so the parked client must see
  # `onRenderProcessGone` rather than a blank page later.
  runq "adb shell ps -A | grep sandboxed_process | awk '{print \$2}' | while read -r p; do adb shell kill -9 \"\$p\"; done"
  sleep 8
  screenshot 09-renderer-killed
  after="$(doc_gets)"
  dead_lines="$(plog | grep '^dead ' || true)"
  if [ -z "$dead_lines" ]; then
    # This is NOT an environment limit: run 49044078852 proved the kill reaches
    # the parked view on this very emulator (root and a live renderer are
    # asserted above). An empty pool log means either the kill no-opped or
    # parkedLivenessClient.onRenderProcessGone regressed — i.e. the pool would
    # re-attach a dead surface. Fail loudly instead of skipping the reload
    # assertions (round 3's blocking defect: this used to be an `ASSERT N/A`
    # that let a regression exit 0).
    bad "A6 the parked view never reported its renderer dead — no 'dead' line on TunnPool after SIGKILLing the renderer; a regression in the dead-flag path or a no-op kill, never an environment limit"
  else
    ok "A6 the parked view reported its renderer dead (pool log: $(printf '%s' "$dead_lines" | tr '\n' ' '))"
    # Only now is "the renderer is dead" actually true, so this comparison
    # means something: a parked view must not auto-reload when its renderer dies.
    expect_eq "A6 document GETs while the renderer is dead and the preview is parked (no auto-reload)" "$mid" "$after"
  fi
  if ! restore_preview "A6 restore-after-kill"; then return 1; fi
  sleep 10
  screenshot 09b-reopened
  after="$(doc_gets)"
  if [ -n "$dead_lines" ]; then
    expect_gt "A6 document GETs after the parked renderer died and the preview was restored" "$mid" "$after"
  else
    bad "A6 the dead parked view was never recreated, so its reload could not be asserted — the dead flag was never observed (see the failure above)"
  fi
  expect_eq "A6 a live WebView is back" "1" "$(webview_count)"
}

hold() {
  [ "${HOLD_SECONDS:-0}" -gt 0 ] || return 0
  note "hold — the machine stays up for live inspection" \
    "ssh ${NODE_NAME}.tunn (see the workflow header) · ${HOLD_SECONDS}s"
  local i=0
  while [ "$i" -lt "$HOLD_SECONDS" ]; do
    sleep 30
    i=$((i + 30))
    if [ $((i % 300)) -eq 0 ]; then echo "hold: ${i}s of ${HOLD_SECONDS}s" | tee -a "$EVID"; fi
  done
}

main() {
  : > "$EVID"
  note "android dev-preview pool acceptance" \
    "$(date -u) · mode=${MODE} · node=${NODE_NAME} · api=${API_LEVEL:-?}"

  if ! phase_boot; then capture_all; note "result" "BOOT FAILED — nothing was established"; exit 1; fi
  if ! phase_pair; then capture_all; note "result" "NOT ENROLLED — nothing was established"; exit 1; fi

  # Snapshot the assertion counter BEFORE the mode block: phase_pair already
  # calls `ok` once, so comparing the absolute count would be vacuous.
  local asserted_before="$ASSERTED"
  if [ "$MODE" = "assert" ]; then
    if ! open_terminal_for_node; then
      bad "could not open the terminal for $NODE_NAME — no assertion downstream of it could be driven"
    else
      print_dev_url
      if open_dev_preview / "the dev preview"; then
        a1_minimize_restore
        a2_node_switch_and_leave_return
        a3_tab_switch
        a4_hidden_not_torn_down
        a5_cap_and_lru
        a6_dead_parked_view
      fi
    fi
    screenshot 99-final
    [ "$ASSERTED" -gt "$asserted_before" ] || bad "mode=assert finished with zero pool assertions driven (counter did not move from $asserted_before) — this is the failure this file exists to prevent"
  else
    note "probe mode" "no assertion was run in this mode (boot + install + hold only)"
  fi

  capture_all
  note "pool transitions (the app's own narration, adb logcat -s TunnPool)" \
    "$(plog | head -60 | tr '\n' ' ')"
  note "result" \
    "established: ${ASSERTED} · unestablishable here: ${NOTEST} · failures: ${FAILURES}"
  hold
  [ "$FAILURES" -eq 0 ] || exit 1
}

main "$@"