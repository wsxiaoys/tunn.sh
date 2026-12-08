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

mkdir -p "$out"
cd "$root"

# Default to the host architecture so both Apple Silicon (arm64) and Intel
# (amd64) Macs work; set GOARCH=... to override.
arch="${GOARCH:-$(go env GOARCH)}"
CGO_ENABLED=1 GOOS=darwin GOARCH="$arch" go build \
  -buildmode=c-shared \
  -o "$out/libtunn.dylib" \
  ./cmd/libtunn

echo "built $out/libtunn.dylib (+ libtunn.h)"
