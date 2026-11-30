#!/bin/sh
# build_tunn_dial_ios.sh — build the embedded Go `tunn dial` engine (libtunn.a
# + libtunn.h) for the Flutter iOS app as a static TunnDial.xcframework. Run on
# macOS with Go and Xcode installed; the same build is `make dial-lib-ios` from
# the repo root.
#
# Unlike macOS (which loads a side-loaded libtunn.dylib at runtime), iOS links
# the engine statically into Runner.app and resolves the exported C symbols
# (tunn_dial_start / tunn_dial_stop / tunn_dial_status / tunn_netcheck /
# tunn_dial_free) at runtime through DynamicLibrary.process() — see
# lib/features/terminal/data/tunn_dial_library.dart. Runner.xcodeproj
# force-loads the matching slice's libtunn.a and roots all five symbols, so the
# linker neither drops the archive nor dead-strips them in Release builds.
set -eu

script_dir="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$script_dir/../.." && pwd)"
out="$root/flutter/ios/Frameworks/TunnDial.xcframework"
work="$root/flutter/ios/Frameworks/.build"

# Rebuild from scratch so a stale slice never rides into the xcframework.
rm -rf "$out" "$work"
mkdir -p "$work"
cd "$root"

# build_slice <sdk-name> <min-flag> <goarch> <carch> <dest-dir>
# Compiles cmd/libtunn as a c-archive for the given Xcode SDK and arch, and
# drops the generated header into <dest-dir>-headers (kept header-only so
# xcodebuild does not copy the .a into the slice's Headers/). <goarch> is Go's
# arch name (amd64), <carch> the clang one (x86_64).
build_slice() {
  sdk="$1"
  min_flag="$2"
  goarch="$3"
  carch="$4"
  dest="$5"
  sdk_path="$(xcrun --sdk "$sdk" --show-sdk-path)"
  cc_path="$(xcrun --sdk "$sdk" -f clang)"
  mkdir -p "$dest" "$dest-headers"
  CGO_ENABLED=1 GOOS=ios GOARCH="$goarch" \
    CC="$cc_path" \
    CGO_CFLAGS="-isysroot $sdk_path -arch $carch $min_flag" \
    CGO_LDFLAGS="-isysroot $sdk_path -arch $carch $min_flag" \
    go build -buildmode=c-archive -o "$dest/libtunn.a" ./cmd/libtunn
  cp "$dest/libtunn.h" "$dest-headers/libtunn.h"
  echo "built $dest/libtunn.a"
}

slices=""
build_slice iphoneos "-mios-version-min=13.0" arm64 arm64 "$work/device"
slices="$slices -library $work/device/libtunn.a -headers $work/device-headers"

# The simulator slice is best-effort: it needs the iPhoneSimulator SDK, which a
# device-only Xcode install may lack. It is fat (arm64 + x86_64) because
# `flutter build ios --simulator` produces a universal binary; a thin slice would
# leave one arch's symbols undefined at link time.
if sim_sdk="$(xcrun --sdk iphonesimulator --show-sdk-path 2>/dev/null)" && [ -n "$sim_sdk" ]; then
  build_slice iphonesimulator "-mios-simulator-version-min=13.0" arm64 arm64 "$work/sim-arm64"
  build_slice iphonesimulator "-mios-simulator-version-min=13.0" amd64 x86_64 "$work/sim-x86_64"
  mkdir -p "$work/sim" "$work/sim-headers"
  lipo -create "$work/sim-arm64/libtunn.a" "$work/sim-x86_64/libtunn.a" -output "$work/sim/libtunn.a"
  cp "$work/sim-arm64/libtunn.h" "$work/sim-headers/libtunn.h"
  slices="$slices -library $work/sim/libtunn.a -headers $work/sim-headers"
else
  echo "note: iPhoneSimulator SDK not found; building a device-only xcframework" >&2
fi

# shellcheck disable=SC2086
xcodebuild -create-xcframework $slices -output "$out"

echo "built $out"
ls -R "$out"
