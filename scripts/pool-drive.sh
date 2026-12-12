#!/usr/bin/env bash
# pool-drive.sh — the assertion driver for .github/workflows/android-pool.yml.
#
# It runs on the CI host (not inside the emulator) with `adb` pointed at the
# emulator that runs the app under test, and it decides every assertion from
# MACHINE-READABLE evidence only:
#
#   * the stub dev server's request log (`scripts/pool-stub.py`) — how many
#     document GETs the page took, i.e. whether it was reloaded;
#   * `dumpsys meminfo <app>` — how many WebViews are alive, i.e. whether a
#     hidden preview was destroyed and whether the 15-view cap held;
#   * the app's own rendered state (`uiautomator dump`, after accessibility is
#     turned on) — whether the app finished enrolling in a room: its Room page
#     shows "you are <device>" and the node. (Not a prefs file: on Android the
#     app writes no `prefs.json` anywhere — verified with a whole-device
#     `find` — so a probe that reads one can never be true.)
#
# Screenshots are supporting artifacts for a human reading the run; no verdict
# is taken from one. An assertion that cannot be established FAILS the run: a
# green job that asserted nothing is the failure mode this file exists to
# prevent.
#
# ── calibration ────────────────────────────────────────────────────────────
# Everything that depends on the app's layout is a constant in this section.
# Text-based taps go through `tap_text` (uiautomator, needs Flutter to publish
# semantics — `semantics_on` tries to enable that). The terminal's own text is
# custom-painted and publishes no semantics, so the two taps that land on
# terminal content (the printed dev-server URL) use screen-relative fractions
# the same way the spike's driver did.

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

# Tap targets, as fractions of the screen (the AVD is a fixed profile, so
# these are stable). CALIBRATED_DEFAULTS below were taken from a probe run on
# `pixel_5` (1080x2340); adjust after inspection if a layout changed.
SHEET_ACTION_TEXT="${SHEET_ACTION_TEXT:-Preview}"
SHEET_TITLE_TEXT="${SHEET_TITLE_TEXT:-Open link}"
# The terminal's input line, in screen percents (tap_at takes percents — it does
# integer arithmetic, so a fraction like 0.30 is a hard error).
INPUT_FX="${INPUT_FX:-37}"
INPUT_FY="${INPUT_FY:-88}"

FAILURES=0
SCREEN_W=0
SCREEN_H=0

# ── evidence plumbing ────────────────────────────────────────────────────────
note() { printf '\n### %s\n\n%s\n' "$1" "${2:-}" | tee -a "$EVID"; }
run() {
  printf '\n```console\n$ %s\n' "$*" | tee -a "$EVID"
  local rc=0
  "$@" 2>&1 | tee -a "$EVID" || rc=$?
  echo '```' | tee -a "$EVID"
  return $rc
}
runq() { run sh -c "$*"; }
ok() { printf 'ASSERT OK   %s\n' "$*" | tee -a "$EVID"; }
bad() { printf 'ASSERT FAIL %s\n' "$*" | tee -a "$EVID"; FAILURES=$((FAILURES + 1)); }
expect_eq() { # label expected actual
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
doc_gets() {
  stub_stats | tr -d ' \n' | grep -o '"document_gets":[0-9]*' | grep -o '[0-9]*' | head -1
}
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
# accessibility is on (Flutter publishes content-desc/bounds into the
# uiautomator dump).
ui_dump() { adb exec-out uiautomator dump /dev/tty 2>/dev/null | tr -d '\r'; }
# One uiautomator dump costs seconds of CPU on a software-rendered emulator, so
# cache it briefly: the poll loops below ask the same question every few
# seconds, and an unthrottled dump storm wedged the AVD's launcher in run
# 49021407868 ("Pixel Launcher isn't responding").
UI_DUMP_AT=0
ui_dump_cached() {
  local now
  now="$(date +%s)"
  if [ $((now - UI_DUMP_AT)) -ge 10 ]; then
    dump_ui >/dev/null 2>&1 || true
    UI_DUMP_AT="$now"
  fi
}
ui_has() { ui_dump_cached; grep -Fq -- "$1" /tmp/ui.xml; }
ui_tap() { UI_DUMP_AT=0; tap_text "$1" 1; }
enrolled() {
  # "you are <device>" and this node listed on the app's own Room tab.
  if ! ui_has "you are"; then ui_tap "Room" >/dev/null 2>&1 || true; sleep 2; fi
  ui_has "you are" && ui_has "$NODE_NAME"
}

# ── UI driving ───────────────────────────────────────────────────────────────
semantics_on() {
  # Flutter publishes its semantics tree once Android accessibility is on, which
  # is what makes the uiautomator dump useful for text-based taps.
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
dump_ui() {
  adb exec-out uiautomator dump /dev/tty 2>/dev/null | tr -d '\r' | sed 's/></>\n</g' > /tmp/ui.xml
  wc -l < /tmp/ui.xml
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
      return 0
    fi
    sleep 2
    i=$((i + 1))
  done
  echo "could not find '$text' in the UI hierarchy after $tries tries" | tee -a "$EVID"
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
focus_input_line() {
  # The placeholder is a hint, not always in the semantics tree, so this is a
  # best-effort shortcut; the coordinate tap below is the reliable path.
  if tap_text "Type a line" 1 >/dev/null 2>&1; then return 0; fi
  tap_at "$INPUT_FX" "$INPUT_FY"
}
run_in_terminal() { # command text (a plain line for the remote shell)
  focus_input_line
  sleep 2
  type_text "$1"
  sleep 1
  press KEYCODE_ENTER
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
      echo "waiting for enrolment (${waited}s / ${PAIR_TIMEOUT}s); app ui: $(ui_dump | grep -o 'you are [^"]*' | head -1)" | tee -a "$EVID"
      screenshot "pair-wait-${waited}"
    fi
    sleep 5
    waited=$((waited + 5))
  done
  bad "the app never enrolled in a room within ${PAIR_TIMEOUT}s (pairing is a documented manual line)"
  return 1
}

open_terminal_for_node() {
  note "open the terminal for node ${NODE_NAME}"
  tap_text "$NODE_NAME" 30 || return 1
  sleep 15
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
    if ui_has "$SHEET_TITLE_TEXT"; then
      note "url row" "tap at x=$((SCREEN_W * 10 / 100)) y=$y opened the '$SHEET_TITLE_TEXT' sheet"
      return 0
    fi
    y=$((y + SCREEN_H * 2 / 100))
  done
  return 1
}

open_dev_preview() {
  note "open the dev preview by tapping the printed URL (row found by probing)"
  tap_url_row || {
    bad "no tap down the terminal found the '$SHEET_TITLE_TEXT' sheet"
    return 1
  }
  sleep 3
  screenshot 03-url-sheet
  if ! tap_text "$SHEET_TITLE_TEXT" 8 >/dev/null 2>&1; then
    bad "the URL tap showed no '$SHEET_TITLE_TEXT' sheet"
    return 1
  fi
  tap_text "$SHEET_ACTION_TEXT" 10 || {
    bad "the tap sheet never offered '$SHEET_ACTION_TEXT'"
    return 1
  }
  sleep 15
  screenshot 04-dev-preview
}

a1_minimize_restore() {
  note "assertion 1 — zero reload on minimize/restore"
  local before after wv_before
  before="$(doc_gets)"
  expect_eq "A1 document GETs after opening the preview" "1" "$before"
  wv_before="$(webview_count)"
  press KEYCODE_HOME
  sleep 6
  screenshot 05-backgrounded
  runq "adb shell am start -n $APP_ID/.MainActivity"
  sleep 10
  after="$(doc_gets)"
  expect_eq "A1 document GETs after minimize → restore" "$before" "$after"
  expect_eq "A1 live WebViews after minimize → restore" "$wv_before" "$(webview_count)"
}

a2_node_switch() {
  note "assertion 2 — zero reload on node switch (terminal node switcher: tap the Room button, pick the node, return)"
  local before after
  before="$(doc_gets)"
  tap_text "Room" 8 >/dev/null 2>&1 || true
  sleep 5
  screenshot 06-node-switch-room
  tap_text "$NODE_NAME" 8 >/dev/null 2>&1 || true
  sleep 12
  after="$(doc_gets)"
  expect_eq "A2 document GETs across a node switch" "$before" "$after"
}

a3_tab_switch() {
  note "assertion 3 — zero reload on tab switch"
  local before after switched=0
  before="$(doc_gets)"
  # Switch away and back. If the app offers no tab affordance the assertion
  # cannot be established, and an unestablished assertion FAILS the run rather
  # than passing because nothing happened.
  if tap_text "new tab" 6 >/dev/null 2>&1; then switched=1; fi
  sleep 6
  screenshot 07-other-tab
  if [ "$switched" = 1 ] && tap_text "new tab" 6 >/dev/null 2>&1; then
    sleep 12
  else
    bad "A3: no tab affordance ('new tab') in the terminal page, so the tab switch could not be driven"
    return 1
  fi
  after="$(doc_gets)"
  expect_eq "A3 document GETs across a tab switch" "$before" "$after"
}

a4_hidden_not_torn_down() {
  note "assertion 4 — a hidden (not evicted) preview is not destroyed"
  local count
  count="$(webview_count)"
  expect_eq "A4 live WebViews with the preview hidden" "1" "$count"
  note "stub server stats" "$(stub_stats)"
}

a5_cap_and_lru() {
  note "assertion 5 — cap 15 with the LRU executing natively"
  local i last
  for i in $(seq 2 16); do
    open_terminal_for_node || { bad "A5 could not reopen the terminal for preview ${i}"; break; }
    run_in_terminal "echo ${NODE_URL}/page/${i}"
    sleep 6
    tap_url_row || { bad "A5 could not find the printed URL for preview ${i}"; break; }
    sleep 3
    tap_text "$SHEET_ACTION_TEXT" 10 >/dev/null 2>&1 || { bad "A5 could not open preview ${i}"; break; }
    sleep 12
    last="$i"
  done
  sleep 10
  screenshot 08-cap
  expect_eq "A5 live WebViews after opening ${last:-0} previews" "15" "$(webview_count)"
  note "A5 document GETs" "$(doc_gets)"
}

a6_dead_parked_view() {
  note "assertion 6 — a dead parked renderer is recreated, not re-attached blank"
  local before after
  press KEYCODE_HOME
  sleep 6
  before="$(doc_gets)"
  run adb root
  runq "adb shell ps -A | grep sandboxed_process || true"
  # The SAME probe-B technique the spike validated: SIGKILL the sandboxed
  # WebView renderer while the view is parked, so the parked client must see
  # `onRenderProcessGone` rather than a blank page later.
  runq "adb shell ps -A | grep sandboxed_process | awk '{print \$2}' | while read -r p; do adb shell kill -9 \"\$p\"; done"
  sleep 6
  screenshot 09-renderer-killed
  runq "adb shell am start -n $APP_ID/.MainActivity"
  sleep 12
  # Reopening the evicted/dead preview must issue a real load rather than
  # re-attach a dead WebView (spike probe B: a dead parked view cannot be
  # detected by an exception — evaluateJavascript returns null).
  tap_text "$NODE_NAME" 8 >/dev/null 2>&1 || true
  sleep 12
  after="$(doc_gets)"
  expect_gt "A6 document GETs after the renderer died and the preview was reopened" "$before" "$after"
}

hold() {
  [ "${HOLD_SECONDS:-0}" -gt 0 ] || return 0
  note "hold — the machine stays up for live inspection" \
    "ssh ci-android.tunn (see the workflow header) · ${HOLD_SECONDS}s"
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

  if [ "$MODE" = "assert" ]; then
    if open_terminal_for_node; then
      print_dev_url
      if open_dev_preview; then
        a1_minimize_restore
        a2_node_switch
        a3_tab_switch
        a4_hidden_not_torn_down
        a5_cap_and_lru
        a6_dead_parked_view
      fi
    fi
    screenshot 99-final
  else
    note "probe mode" "no assertion was run in this mode"
  fi

  capture_all
  note "result" "assertion failures: ${FAILURES}"
  hold
  [ "$FAILURES" -eq 0 ] || exit 1
}

main "$@"
