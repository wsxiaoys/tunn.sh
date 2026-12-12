#!/usr/bin/env bash
# End-to-end driver for the Android WebView keep-alive pool spike.
#
# Stages server.py and probe_app/ onto tinybox, builds the APK, boots the
# tunn_api35 AVD headless, installs and runs the selected probe(s), pulls the
# app result log + HTTP server log back, and prints them.
#
# Usage:
#   ./driver.sh [--probe A|B|C|D|DAB] [--memory <MB>] [--idle-sec <N>] [--skip-build]
#
# Examples:
#   ./driver.sh --probe DAB
#   ./driver.sh --probe A --idle-sec 65
#   ./driver.sh --probe B
#   ./driver.sh --probe C --memory 4096
#   ./driver.sh --probe D

[ -n "${BASH_VERSION:-}" ] || exec bash "$0" "$@"

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
HOST="${TINYBOX_HOST:-tinybox.tunn}"
REMOTE_DIR="${REMOTE_DIR:-~/spike-android-webview-pool}"
PROBE="DAB"
MEMORY_MB=""
IDLE_SEC="65"
SKIP_BUILD="0"
SERVER_PORT="8765"
AVD_NAME="tunn_api35"
PKG="sh.tunn.probe.probe_app"
LOCAL_OUT_DIR=""

while [[ $# -gt 0 ]]; do
  case "$1" in
    --probe)
      PROBE="$(printf '%s' "$2" | tr '[:lower:]' '[:upper:]')"
      shift 2
      ;;
    --memory)
      MEMORY_MB="$2"
      shift 2
      ;;
    --idle-sec)
      IDLE_SEC="$2"
      shift 2
      ;;
    --skip-build)
      SKIP_BUILD="1"
      shift
      ;;
    --out-dir)
      LOCAL_OUT_DIR="$2"
      shift 2
      ;;
    -h|--help)
      sed -n '2,18p' "$0"
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      exit 2
      ;;
  esac
done

echo "=== Staging spike files to ${HOST}:${REMOTE_DIR} ==="
ssh -o BatchMode=yes "${HOST}" "mkdir -p ${REMOTE_DIR}/probe_app"
tar -C "${SCRIPT_DIR}" \
  --exclude='.dart_tool' \
  --exclude='build' \
  --exclude='.gradle' \
  --exclude='.idea' \
  --exclude='local.properties' \
  --exclude='results' \
  -czf - server.py probe_app \
  | ssh -o BatchMode=yes "${HOST}" "tar -C ${REMOTE_DIR} -xzf -"

echo "=== Running probe(s) '${PROBE}' on ${HOST} (memory=${MEMORY_MB:-default}, idle_sec=${IDLE_SEC}) ==="
ssh -o BatchMode=yes "${HOST}" "cat > ${REMOTE_DIR}/run_remote.sh && chmod +x ${REMOTE_DIR}/run_remote.sh" <<'REMOTE_EOF'
#!/usr/bin/env bash
set -euo pipefail

export ANDROID_HOME="$HOME/opt/android-sdk"
export ANDROID_SDK_ROOT="$HOME/opt/android-sdk"
export JAVA_HOME="$HOME/opt/jdk-17"
export PATH="$HOME/opt/flutter/bin:$JAVA_HOME/bin:$ANDROID_HOME/platform-tools:$ANDROID_HOME/emulator:$PATH"

WORK_DIR="${REMOTE_DIR:-$HOME/spike-android-webview-pool}"
WORK_DIR="${WORK_DIR/#\~/$HOME}"
APP_DIR="$WORK_DIR/probe_app"
RES_DIR="$WORK_DIR/results"
mkdir -p "$RES_DIR"
rm -f "$RES_DIR"/*.log "$RES_DIR"/*.txt

SERVER_PID=""
EMU_PID=""

cleanup() {
  if [[ -n "$SERVER_PID" ]]; then
    kill "$SERVER_PID" 2>/dev/null || true
  fi
  if [[ -n "$EMU_PID" ]]; then
    adb emu kill </dev/null >/dev/null 2>&1 || true
    sleep 2
    kill -9 "$EMU_PID" 2>/dev/null || true
    pkill -9 -f "qemu-system-x86_64.*${AVD_NAME}" 2>/dev/null || true
  fi
}
trap cleanup EXIT

# Configure local.properties for Gradle.
cat > "$APP_DIR/android/local.properties" <<EOF
sdk.dir=$ANDROID_HOME
flutter.sdk=$HOME/opt/flutter
EOF

if [[ "$SKIP_BUILD" != "1" ]]; then
  echo "--- flutter pub get & flutter analyze ---"
  (cd "$APP_DIR" && flutter pub get && flutter analyze)
  echo "--- flutter build apk --debug ---"
  (cd "$APP_DIR" && flutter build apk --debug)
fi

APK_PATH="$APP_DIR/build/app/outputs/flutter-apk/app-debug.apk"
if [[ ! -f "$APK_PATH" ]]; then
  echo "ERROR: APK not found at $APK_PATH" >&2
  exit 1
fi

# Stop any leftover emulator so boot flags (especially -memory) take effect cleanly.
if adb devices | grep -q 'emulator-'; then
  echo "--- Stopping existing emulator ---"
  adb emu kill </dev/null >/dev/null 2>&1 || true
  sleep 3
fi

# Start HTTP probe server.
SERVER_LOG="$RES_DIR/server.log"
: > "$SERVER_LOG"
python3 "$WORK_DIR/server.py" --host 0.0.0.0 --port "$SERVER_PORT" --log "$SERVER_LOG" </dev/null >/dev/null 2>&1 &
SERVER_PID=$!
for _ in $(seq 1 30); do
  if curl -fsS "http://127.0.0.1:${SERVER_PORT}/health" >/dev/null 2>&1; then
    break
  fi
  sleep 0.2
done
echo "--- server.py listening on 0.0.0.0:${SERVER_PORT} (pid=${SERVER_PID}) ---"

# Boot AVD headless.
EMU_FLAGS=(
  -avd "$AVD_NAME"
  -no-window
  -no-snapshot
  -no-audio
  -gpu swiftshader_indirect
  -no-boot-anim
)
if [[ -n "$MEMORY_MB" ]]; then
  EMU_FLAGS+=(-memory "$MEMORY_MB")
fi
echo "EMULATOR_CMD: $ANDROID_HOME/emulator/emulator ${EMU_FLAGS[*]}"
"$ANDROID_HOME/emulator/emulator" "${EMU_FLAGS[@]}" </dev/null >"$RES_DIR/emulator.log" 2>&1 &
EMU_PID=$!

echo "--- Waiting for emulator boot ---"
adb wait-for-device </dev/null
BOOT_OK=0
for _ in $(seq 1 180); do
  boot_val="$(adb shell getprop sys.boot_completed </dev/null 2>/dev/null | tr -d '\r' || true)"
  if [[ "$boot_val" == "1" ]]; then
    BOOT_OK=1
    break
  fi
  sleep 2
done
if [[ "$BOOT_OK" != "1" ]]; then
  echo "ERROR: Emulator did not finish booting within timeout" >&2
  tail -n 40 "$RES_DIR/emulator.log" >&2
  exit 1
fi

# Wait for package manager to be ready before installing.
for _ in $(seq 1 30); do
  if adb shell pm path android </dev/null >/dev/null 2>&1; then
    break
  fi
  sleep 1
done

# Print emulator memory info from inside guest to verify -memory took effect.
echo "--- Guest /proc/meminfo (MemTotal) ---"
adb shell "grep -E 'MemTotal|MemAvailable' /proc/meminfo" </dev/null | tr -d '\r' || true

# Keep screen awake and unlocked.
adb shell wm dismiss-keyguard </dev/null >/dev/null 2>&1 || true
adb shell input keyevent 82 </dev/null >/dev/null 2>&1 || true

echo "--- Installing APK ---"
adb install -r -g "$APK_PATH" </dev/null

DEVICE_FILES_DIR="/sdcard/Android/data/${PKG}/files"
DEVICE_LOG="${DEVICE_FILES_DIR}/probe_results.log"

run_single_probe() {
  local p="$1"
  echo ""
  echo "================ PROBE ${p} ================"
  adb shell am force-stop "$PKG" </dev/null || true
  adb shell rm -f "$DEVICE_LOG" "${DEVICE_FILES_DIR}/resume_b" </dev/null || true

  adb shell am start -W -n "${PKG}/.MainActivity" \
    --es probe "$p" \
    --es server "http://10.0.2.2:${SERVER_PORT}" \
    --ei idle_sec "$IDLE_SEC" \
    --ei cap 15 </dev/null

  if [[ "$p" == "B" ]]; then
    echo "--- Waiting for Probe B READY_FOR_RENDERER_KILL ---"
    local ready=0
    for _ in $(seq 1 120); do
      if adb shell "grep -q 'READY_FOR_RENDERER_KILL' '$DEVICE_LOG'" </dev/null 2>/dev/null; then
        ready=1
        break
      fi
      sleep 1
    done
    if [[ "$ready" != "1" ]]; then
      echo "ERROR: Probe B never reached READY_FOR_RENDERER_KILL" >&2
      adb shell cat "$DEVICE_LOG" </dev/null 2>/dev/null || true
      exit 1
    fi

    echo "--- Running adb root to kill sandboxed WebView renderer ---"
    adb root </dev/null
    adb wait-for-device </dev/null
    sleep 1
    echo "--- Processes BEFORE renderer kill ---"
    adb shell "ps -A | grep -E 'probe_app|webview|sandboxed'" </dev/null | tr -d '\r' || true

    local renderer_pids
    renderer_pids="$(adb shell "ps -A -o PID,NAME | grep 'sandboxed_process' | awk '{print \$1}'" </dev/null 2>/dev/null | tr -d '\r' || true)"
    echo "RENDERER_PIDS_TO_KILL: ${renderer_pids:-<none>}"
    if [[ -n "$renderer_pids" ]]; then
      for pid in $renderer_pids; do
        echo "Killing renderer PID $pid with SIGKILL"
        adb shell kill -9 "$pid" </dev/null
      done
    else
      echo "WARNING: No sandboxed_process PID found!"
    fi
    sleep 2
    echo "--- Processes AFTER renderer kill ---"
    adb shell "ps -A | grep -E 'probe_app|webview|sandboxed'" </dev/null | tr -d '\r' || true

    echo "--- Signaling Probe B to resume (touch resume_b) ---"
    adb shell "touch '${DEVICE_FILES_DIR}/resume_b'" </dev/null
  fi

  local done_ok=0
  local max_wait=240
  for _ in $(seq 1 "$max_wait"); do
    if adb shell "grep -q 'DONE probe=${p}' '$DEVICE_LOG'" </dev/null 2>/dev/null; then
      done_ok=1
      break
    fi
    sleep 1
  done

  if [[ "$done_ok" != "1" ]]; then
    echo "ERROR: Probe ${p} timed out waiting for DONE" >&2
    adb shell cat "$DEVICE_LOG" </dev/null 2>/dev/null || true
    exit 1
  fi

  if [[ "$p" == "C" ]]; then
    echo "--- Probe C: dumpsys meminfo ${PKG} ---"
    adb shell dumpsys meminfo "$PKG" </dev/null | tr -d '\r' | tee "$RES_DIR/probe_C_meminfo.txt"
    echo "--- Probe C: /proc/<pid>/status (VmRSS/VmSize/RssAnon/RssFile) ---"
    local app_pid
    app_pid="$(adb shell pidof -s "$PKG" </dev/null 2>/dev/null | tr -d '\r' || true)"
    if [[ -n "$app_pid" ]]; then
      echo "APP_PID=$app_pid"
      adb shell "grep -E '^(Name|Pid|VmSize|VmRSS|RssAnon|RssFile|RssShmem):' /proc/${app_pid}/status" </dev/null | tr -d '\r' | tee "$RES_DIR/probe_C_proc_status.txt"
    fi
    echo "--- Probe C: WebView/app processes ---"
    adb shell "ps -A -o PID,RSS,VSZ,NAME | grep -E 'probe_app|sandboxed'" </dev/null | tr -d '\r' | tee "$RES_DIR/probe_C_ps.txt"
  fi

  adb pull "$DEVICE_LOG" "$RES_DIR/probe_${p}_results.log" </dev/null >/dev/null
  echo "--- Probe ${p} app result log ---"
  cat "$RES_DIR/probe_${p}_results.log"
}

for (( i=0; i<${#PROBE}; i++ )); do
  ch="${PROBE:$i:1}"
  run_single_probe "$ch"
done

echo ""
echo "================ HTTP SERVER REQUEST LOG ================"
cat "$SERVER_LOG"
echo "================ HTTP SERVER STATS ================"
curl -fsS "http://127.0.0.1:${SERVER_PORT}/stats"
echo ""
REMOTE_EOF

ssh -n -o BatchMode=yes -o ServerAliveInterval=15 -o ServerAliveCountMax=6 "${HOST}" \
  "PROBE='${PROBE}' MEMORY_MB='${MEMORY_MB}' IDLE_SEC='${IDLE_SEC}' SKIP_BUILD='${SKIP_BUILD}' SERVER_PORT='${SERVER_PORT}' AVD_NAME='${AVD_NAME}' PKG='${PKG}' REMOTE_DIR='${REMOTE_DIR}' bash ${REMOTE_DIR}/run_remote.sh"

if [[ -n "$LOCAL_OUT_DIR" ]]; then
  mkdir -p "$LOCAL_OUT_DIR"
  scp -o BatchMode=yes "${HOST}:${REMOTE_DIR}/results/*" "${LOCAL_OUT_DIR}/" >/dev/null 2>&1 || true
fi
