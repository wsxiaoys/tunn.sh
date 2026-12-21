#!/bin/sh
# build_tunn_dial_ios.sh — build the embedded Go `tunn dial` engine (libtunn.a
# + libtunn.h) for the Flutter iOS app as a static TunnDial.xcframework. Run on
# macOS with Go and Xcode installed; the same build is `make dial-lib-ios` from
# the repo root.
#
# Unlike macOS (which loads a side-loaded libtunn.dylib at runtime), iOS links
# the engine statically into Runner.app and resolves the exported C symbols
# (declared via `//export` in cmd/libtunn/export.go) at runtime through
# DynamicLibrary.process() —
# see lib/core/native/tunn_native_library.dart. Runner.xcodeproj is
# what makes that work, in two parts (the second is the one that is easy to
# miss):
#
#   * force-load the matching slice's libtunn.a and root every symbol with
#     $(TUNN_EXPORT_LDFLAGS) (from ios/Flutter/TunnExports.xcconfig, passing
#     -Wl,-u,<sym>), so the linker neither drops the archive nor dead-strips the
#     functions, and *export* them (-Wl,-exported_symbols_list,
#     ios/Runner/tunn-exports.txt) so the main executable's export trie states
#     the set it carries (both derived from cmd/libtunn/export.go via
#     `make ffi-exports`). DynamicLibrary.process() is dlsym against that trie,
#     and -Wl,-u only *roots* a symbol — the list is what pins the contract;
#   * keep the archive's Install step from wiping them again: Xcode's Release
#     strip style is `all`, and on a main executable that is a full `strip`
#     after linking which empties the symbol table and the export trie. The
#     Runner target therefore sets STRIP_STYLE = non-global — measured, that is
#     the part that fixes the archive (an unstripped device build exports the
#     symbols even without the explicit list). This is why only the shipped
#     build was broken: `flutter build ios --release` never strips, so a device
#     or simulator run resolved the engine fine.
set -eu

script_dir="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$script_dir/../.." && pwd)"
out="$root/flutter/ios/Frameworks/TunnDial.xcframework"
work="$root/flutter/ios/Frameworks/.build"

exports_src="$root/cmd/libtunn/export.go"
if [ ! -f "$exports_src" ]; then
  echo "build_tunn_dial_ios: $exports_src: missing" >&2
  exit 1
fi
want_symbols="$(sed -n 's|^//export[[:space:]]\{1,\}\([A-Za-z_][A-Za-z0-9_]*\)[[:space:]]*$|\1|p' "$exports_src" | LC_ALL=C sort)"
if [ -z "$want_symbols" ]; then
  echo "build_tunn_dial_ios: no //export symbols found in $exports_src" >&2
  exit 1
fi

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

slices_mode="${TUNN_IOS_SLICES:-all}"
case "$slices_mode" in
  all|sim) ;;
  *)
    echo "build_tunn_dial_ios: unsupported TUNN_IOS_SLICES=$slices_mode (want all or sim)" >&2
    exit 1
    ;;
esac

build_device=0
if [ "$slices_mode" = "all" ]; then
  build_device=1
fi

build_sim=0
if sim_sdk="$(xcrun --sdk iphonesimulator --show-sdk-path 2>/dev/null)" && [ -n "$sim_sdk" ]; then
  build_sim=1
elif [ "$slices_mode" = "sim" ]; then
  echo "build_tunn_dial_ios: TUNN_IOS_SLICES=sim requested, but iPhoneSimulator SDK not found" >&2
  exit 1
else
  echo "note: iPhoneSimulator SDK not found; building a device-only xcframework" >&2
fi

pids=""
if [ "$build_device" -eq 1 ]; then
  build_slice iphoneos "-mios-version-min=17.0" arm64 arm64 "$work/device" &
  pids="$pids $!"
fi
# The simulator slice is fat (arm64 + x86_64) because
# `flutter build ios --simulator` produces a universal binary; a thin slice would
# leave one arch's symbols undefined at link time.
if [ "$build_sim" -eq 1 ]; then
  build_slice iphonesimulator "-mios-simulator-version-min=17.0" arm64 arm64 "$work/sim-arm64" &
  pids="$pids $!"
  build_slice iphonesimulator "-mios-simulator-version-min=17.0" amd64 x86_64 "$work/sim-x86_64" &
  pids="$pids $!"
fi

rc=0
for pid in $pids; do
  wait "$pid" || rc=1
done
if [ "$rc" -ne 0 ]; then
  exit "$rc"
fi

slices=""
if [ "$build_device" -eq 1 ]; then
  slices="$slices -library $work/device/libtunn.a -headers $work/device-headers"
  check_archive="$work/device/libtunn.a"
else
  check_archive="$work/sim-arm64/libtunn.a"
fi

# The archive only *defines* the symbols; the export list in Runner.xcodeproj
# (ios/Runner/tunn-exports.txt) is what makes the Release binary *export* them —
# see the header comment. Check the definitions here, where the archive is still
# at hand: a weaker check than scripts/release-ios.sh's on the finished binary,
# which is the gate that refuses an upload.
defined=$(nm -gU "$check_archive")
missing=""
sym_count=0
for sym in $want_symbols; do
	sym_count=$((sym_count + 1))
	printf '%s\n' "$defined" | grep -qE "[[:space:]]_${sym}$" || missing="$missing $sym"
done
if [ -n "$missing" ]; then
	echo "build_tunn_dial_ios: $check_archive does not define:$missing" >&2
	exit 1
fi
echo "checked: $check_archive defines all $sym_count exported tunn_* symbols"

if [ "$build_sim" -eq 1 ]; then
  mkdir -p "$work/sim" "$work/sim-headers"
  lipo -create "$work/sim-arm64/libtunn.a" "$work/sim-x86_64/libtunn.a" -output "$work/sim/libtunn.a"
  cp "$work/sim-arm64/libtunn.h" "$work/sim-headers/libtunn.h"
  slices="$slices -library $work/sim/libtunn.a -headers $work/sim-headers"
fi

# shellcheck disable=SC2086
xcodebuild -create-xcframework $slices -output "$out"

echo "built $out"
ls -R "$out"
