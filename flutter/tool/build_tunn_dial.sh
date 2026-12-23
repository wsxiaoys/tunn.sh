#!/bin/sh
# build_tunn_dial.sh — build the embedded Go `tunn dial` library
# (libtunn.dylib + libtunn.h) for the Flutter macOS app. Run on macOS with Go
# and Xcode installed; the same build is `make dial-lib` from the repo root.
#
# The macOS app loads the dylib at runtime through dart:ffi (see
# lib/core/native/tunn_native_library.dart) and, when it is present,
# reaches a tunn.sh room node over the embedded Go dial engine (LAN direct /
# WAN hole punching / relay fallback) instead of the relay bastion two-hop.
set -eu

script_dir="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$script_dir/../.." && pwd)"
out="$root/flutter/macos/Frameworks"

want_symbols="$("$root/scripts/list-ffi-exports.sh")"

mkdir -p "$out"
cd "$root"

# Default to the host architecture so both Apple Silicon (arm64) and Intel
# (amd64) Macs work; set GOARCH=... to override.
arch="${GOARCH:-$(go env GOARCH)}"
CGO_ENABLED=1 GOOS=darwin GOARCH="$arch" \
  CGO_CFLAGS="${CGO_CFLAGS:+$CGO_CFLAGS }-mmacosx-version-min=14.0" \
  CGO_LDFLAGS="${CGO_LDFLAGS:+$CGO_LDFLAGS }-mmacosx-version-min=14.0" \
  go build \
  -buildmode=c-shared \
  -trimpath \
  -ldflags "-s -w" \
  -o "$out/libtunn.dylib" \
  ./cmd/libtunn

defined="$(nm -gU "$out/libtunn.dylib")"
missing=""
sym_count=0
for sym in $want_symbols; do
  sym_count=$((sym_count + 1))
  printf '%s\n' "$defined" | grep -qE "[[:space:]]_${sym}$" || missing="$missing $sym"
done
if [ -n "$missing" ]; then
  echo "build_tunn_dial: $out/libtunn.dylib does not define:$missing" >&2
  exit 1
fi
echo "checked: $out/libtunn.dylib defines all $sym_count exported tunn_* symbols"

echo "built $out/libtunn.dylib (+ libtunn.h)"
