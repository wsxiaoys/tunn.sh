#!/bin/sh
# android-ndk.sh — single source of truth for reading, resolving, and
# installing the Android NDK version pinned in flutter/android/app/build.gradle.kts.
#
# Usage:
#   scripts/android-ndk.sh version   # print pinned ndkVersion
#   scripts/android-ndk.sh path      # resolve ANDROID_NDK_HOME or <sdk>/ndk/<version>
#   scripts/android-ndk.sh install   # ensure <sdk>/ndk/<version> is installed and print its path
set -eu

script_dir="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$script_dir/.." && pwd)"
gradle_file="$root/flutter/android/app/build.gradle.kts"

pinned_version() {
  if [ ! -f "$gradle_file" ]; then
    echo "android-ndk: missing $gradle_file" >&2
    exit 1
  fi
  ver="$(sed -n 's/^[[:space:]]*ndkVersion[[:space:]]*=[[:space:]]*"\([0-9][0-9.]*\)".*/\1/p' "$gradle_file" | head -n 1)"
  if [ -z "$ver" ]; then
    echo "android-ndk: failed to parse ndkVersion from $gradle_file" >&2
    exit 1
  fi
  printf '%s\n' "$ver"
}

cmd="${1:-path}"
case "$cmd" in
  version)
    pinned_version
    ;;
  path)
    if [ -n "${ANDROID_NDK_HOME:-}" ]; then
      if [ ! -d "$ANDROID_NDK_HOME" ]; then
        echo "android-ndk: ANDROID_NDK_HOME=$ANDROID_NDK_HOME not found" >&2
        exit 1
      fi
      printf '%s\n' "$ANDROID_NDK_HOME"
      exit 0
    fi
    ver="$(pinned_version)"
    sdk="${ANDROID_HOME:-${ANDROID_SDK_ROOT:-$HOME/Android/Sdk}}"
    ndk="$sdk/ndk/$ver"
    if [ ! -d "$ndk" ]; then
      echo "android-ndk: pinned Android NDK $ver not found at $ndk (from $gradle_file)" >&2
      exit 1
    fi
    printf '%s\n' "$ndk"
    ;;
  install)
    ver="$(pinned_version)"
    sdk="${ANDROID_SDK_ROOT:-${ANDROID_HOME:-}}"
    if [ -z "$sdk" ]; then
      echo "android-ndk: ANDROID_SDK_ROOT / ANDROID_HOME is not set" >&2
      exit 1
    fi
    ndk="$sdk/ndk/$ver"
    if [ ! -d "$ndk" ]; then
      sdkmanager="$(command -v sdkmanager || true)"
      if [ -z "$sdkmanager" ]; then
        sdkmanager="$sdk/cmdline-tools/latest/bin/sdkmanager"
      fi
      if [ ! -x "$sdkmanager" ]; then
        echo "android-ndk: sdkmanager not found (tried PATH and $sdkmanager)" >&2
        exit 1
      fi
      echo "android-ndk: installing ndk;$ver via $sdkmanager" >&2
      { yes || true; } | "$sdkmanager" "ndk;$ver" >&2
    fi
    if [ ! -d "$ndk" ]; then
      echo "android-ndk: expected NDK directory missing: $ndk" >&2
      exit 1
    fi
    printf '%s\n' "$ndk"
    ;;
  *)
    echo "usage: $0 [version|path|install]" >&2
    exit 2
    ;;
esac
