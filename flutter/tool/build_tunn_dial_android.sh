#!/bin/sh
# build_tunn_dial_android.sh — cross-compile the embedded Go `tunn dial` +
# proxy engine (libtunn.so) for Android ABIs (arm64-v8a + x86_64) into
# flutter/android/app/src/main/jniLibs/<abi>/libtunn.so.
#
# Checks both the exported tunn_* C symbols (from cmd/libtunn/export.go) and
# 16KB ELF LOAD alignment required by Google Play.
set -eu

script_dir="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$script_dir/../.." && pwd)"
out_base="$root/flutter/android/app/src/main/jniLibs"

android_sdk="${ANDROID_HOME:-${ANDROID_SDK_ROOT:-$HOME/Android/Sdk}}"
if [ -n "${ANDROID_NDK_HOME:-}" ]; then
  ndk="$ANDROID_NDK_HOME"
  if [ ! -d "$ndk" ]; then
    echo "build_tunn_dial_android: ANDROID_NDK_HOME=$ndk not found" >&2
    exit 1
  fi
else
  gradle_file="$root/flutter/android/app/build.gradle.kts"
  ndk_version="$(sed -n 's/^[[:space:]]*ndkVersion[[:space:]]*=[[:space:]]*"\([0-9][0-9.]*\)".*/\1/p' "$gradle_file" | head -n 1)"
  if [ -z "$ndk_version" ]; then
    echo "build_tunn_dial_android: failed to parse ndkVersion from $gradle_file" >&2
    exit 1
  fi
  ndk="$android_sdk/ndk/$ndk_version"
  if [ ! -d "$ndk" ]; then
    echo "build_tunn_dial_android: pinned Android NDK $ndk_version not found at $ndk (from $gradle_file)" >&2
    exit 1
  fi
fi

host_tag=""
case "$(uname -s)-$(uname -m)" in
  Linux-x86_64) host_tag="linux-x86_64" ;;
  Darwin-*)     host_tag="darwin-x86_64" ;;
  *) echo "unsupported host: $(uname -s)-$(uname -m)" >&2; exit 1 ;;
esac

toolchain="$ndk/toolchains/llvm/prebuilt/$host_tag/bin"
api_level="${ANDROID_API_LEVEL:-24}"
abis="${ANDROID_ABIS:-arm64-v8a x86_64}"

want_symbols="$("$root/scripts/list-ffi-exports.sh")"
sym_count=0
for _ in $want_symbols; do
  sym_count=$((sym_count + 1))
done

cd "$root"

build_abi() {
  abi="$1"
  case "$abi" in
    arm64-v8a) goarch="arm64"; cc="$toolchain/aarch64-linux-android${api_level}-clang" ;;
    x86_64)    goarch="amd64"; cc="$toolchain/x86_64-linux-android${api_level}-clang" ;;
    *) echo "unsupported ABI: $abi" >&2; exit 1 ;;
  esac

  dest="$out_base/$abi"
  mkdir -p "$dest"
  so="$dest/libtunn.so"

  echo "building $so (GOOS=android GOARCH=$goarch)..."
  CGO_ENABLED=1 GOOS=android GOARCH="$goarch" \
    CC="$cc" \
    CGO_LDFLAGS="-Wl,-z,max-page-size=16384" \
    go build -buildmode=c-shared -trimpath -ldflags "-s -w" -o "$so" ./cmd/libtunn
  rm -f "$dest/libtunn.h"

  # Check all exported C symbols.
  defined="$("$toolchain/llvm-nm" -D --defined-only "$so")"
  missing=""
  for sym in $want_symbols; do
    printf '%s\n' "$defined" | grep -qE "[[:space:]]${sym}$" || missing="$missing $sym"
  done
  if [ -n "$missing" ]; then
    echo "build_tunn_dial_android: $so missing symbols:$missing" >&2
    exit 1
  fi

  # Check 16KB ELF LOAD segment alignment (0x4000 or greater) using POSIX awk
  # hex parsing (GNU awk's strtonum() is not available in macOS BSD awk).
  phdrs="$("$toolchain/llvm-readelf" -lW "$so")"
  bad_align="$(printf '%s\n' "$phdrs" | awk '
    function parse_num(s,    i, c, v) {
      if (s ~ /^0[xX][0-9a-fA-F]+$/) {
        v = 0
        for (i = 3; i <= length(s); i++) {
          c = index("0123456789abcdef", tolower(substr(s, i, 1))) - 1
          v = v * 16 + c
        }
        return v
      }
      return s + 0
    }
    $1 == "LOAD" { loads++; if (parse_num($NF) < 16384) print }
    END { if (loads == 0) print "no LOAD segments found" }
  ')"
  if [ -n "$bad_align" ]; then
    echo "build_tunn_dial_android: $so has LOAD segment with <16KB alignment:" >&2
    echo "$bad_align" >&2
    exit 1
  fi

  echo "checked: $so ($sym_count symbols, 16KB aligned, $(du -h "$so" | cut -f1))"
}

pids=""
for abi in $abis; do
  build_abi "$abi" &
  pids="$pids $!"
done

rc=0
for pid in $pids; do
  wait "$pid" || rc=1
done
exit "$rc"
