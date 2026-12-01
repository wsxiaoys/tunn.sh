#!/bin/sh
# Build the Flutter iOS app, export an App Store .ipa, and upload it to
# TestFlight. Operator-local, in the shape of scripts/sign-clients.sh: the App
# Store Connect API key is only ever a *path* in the environment, and with that
# environment unset the script is a no-op that exits 0.
#
# Why: nothing else turns a green master into a TestFlight build. `flutter build
# ipa` on its own names no team, no export options and has no upload step, and
# leaves the build number to whatever Xcode happens to pick — but TestFlight
# needs the build number to be unique per upload.
#
# Signing vs. upload: the *signing* half of `flutter build ipa` (its internal
# `xcodebuild archive` / `-exportArchive` pass `-allowProvisioningUpdates` but
# no `-authenticationKey*` flags) relies on this Mac's Xcode being signed in to
# the Apple Developer team recorded in the gitignored
# ios/Flutter/Signing.xcconfig. The App Store Connect
# API key set here authenticates the *upload*, not the archive. A fully headless
# archive that also passes -authenticationKeyPath / -authenticationKeyID /
# -authenticationKeyIssuerID to xcodebuild is a separate change, not this one.
#
# Usage:
#   TUNN_ASC_KEY_FILE=/path/AuthKey_ABCDEFGHIJ.p8 \
#   TUNN_ASC_KEY_ID=ABCDEFGHIJ \
#   TUNN_ASC_KEY_ISSUER=00000000-0000-0000-0000-000000000000 \
#     scripts/release-ios.sh
#
#   scripts/release-ios.sh --help
#
# Environment:
#   TUNN_ASC_KEY_FILE     path to the App Store Connect API private key
#                         (AuthKey_<KEY_ID>.p8), never its contents. When any of
#                         the three TUNN_ASC_* is unset the script is a no-op
#                         that exits 0.
#   TUNN_ASC_KEY_ID       the API key id (the <KEY_ID> in the file name).
#   TUNN_ASC_KEY_ISSUER   the API issuer UUID.
#   TUNN_IOS_UPLOADER     altool (default) or itms. See --help.
#   TUNN_IOS_BUILD_NAME   overrides the build name (default: the part of
#                         flutter/pubspec.yaml's `version:` before '+').
#   TUNN_IOS_BUILD_NUMBER overrides the build number (default: the output of
#                         `git rev-list --count HEAD`, monotonic per upload).
#   TUNN_IOS_SKIP_DIAL=1  do not run `make dial-lib-ios`.
#   TUNN_IOS_APP_ID       the App Store Connect *app record* id; when set, the
#                         script prints a direct TestFlight link for it. An
#                         operator value: unset by default, never committed. Not
#                         the bundle-id resource id — a different object.
#   DRY_RUN=1             print every command, run nothing.
#
#   FLUTTER, XCRUN, MAKE, GIT, UNAME  override the tools taken from PATH.
set -eu

usage() {
	cat <<'EOF'
Build the Flutter iOS app, export an App Store .ipa and upload it to TestFlight.

Usage:
  TUNN_ASC_KEY_FILE=... TUNN_ASC_KEY_ID=... TUNN_ASC_KEY_ISSUER=... \
    scripts/release-ios.sh
  scripts/release-ios.sh --help

With any of TUNN_ASC_KEY_FILE / TUNN_ASC_KEY_ID / TUNN_ASC_KEY_ISSUER unset the
script prints a notice and exits 0, so a build without the key stays green.
This is an operator-local step: the App Store Connect key is only ever a *path*
in the environment, never committed to the tree.

It must run on macOS with Xcode (the archive needs it); on any other host it
exits 1 before doing anything — unless DRY_RUN=1, which only prints and is
therefore allowed anywhere.

Environment:
  TUNN_ASC_KEY_FILE      path to the App Store Connect API private key
                         (AuthKey_<KEY_ID>.p8). Required; never its contents.
  TUNN_ASC_KEY_ID        the API key id. Required.
  TUNN_ASC_KEY_ISSUER    the API issuer UUID. Required.
  TUNN_IOS_UPLOADER      uploader to use, one of:
                           altool  (default) xcrun altool --upload-app, the
                                   command Flutter's own `build ipa` output
                                   points at, now deprecated upstream.
                           itms    xcrun iTMSTransporter -m upload, the forward
                                   path.
  TUNN_IOS_BUILD_NAME    build name override (default: flutter/pubspec.yaml's
                         `version:` before '+', e.g. 1.4.14). Must be numeric.
  TUNN_IOS_BUILD_NUMBER  build number override (default: `git rev-list --count
                         HEAD`). Must be numeric and unique per upload.
  TUNN_IOS_SKIP_DIAL=1   skip `make dial-lib-ios` (use an already-built
                         flutter/ios/Frameworks/TunnDial.xcframework).
  TUNN_IOS_APP_ID        App Store Connect app *record* id; when set, the script
                         prints a direct TestFlight link for it. Unset by
                         default (an operator value, never committed). Not the
                         bundle-id resource id — that is a different object.
  DRY_RUN=1              print every command without running it.

  FLUTTER, XCRUN, MAKE, GIT, UNAME  override the tools taken from PATH.

Signing: the signing half of `flutter build ipa` relies on this Mac's Xcode
being signed in to the Apple Developer team in ios/Flutter/Signing.xcconfig;
the API key authenticates the upload.
EOF
}

case "${1:-}" in
-h | --help)
	usage
	exit 0
	;;
esac

root=$(cd "$(dirname "$0")/.." && pwd)
flutter_dir=$root/flutter
plist=$flutter_dir/ios/ExportOptions.plist

# The App Store Connect *app record* id, used only to print a direct TestFlight
# link at the end. It is an operator value: unset by default, never committed.
# It is NOT the bundle-id resource id — that belongs to the registered identifier
# and is a different object; the web UI addresses apps by the app record id.
app_id=${TUNN_IOS_APP_ID:-}

flutter=${FLUTTER:-flutter}
xcrun=${XCRUN:-xcrun}
make=${MAKE:-make}
git=${GIT:-git}
uname=${UNAME:-uname}

dry_run=${DRY_RUN:-}

# --- no-op without the key ---------------------------------------------------

missing=
[ -n "${TUNN_ASC_KEY_FILE:-}" ] || missing="$missing TUNN_ASC_KEY_FILE"
[ -n "${TUNN_ASC_KEY_ID:-}" ] || missing="$missing TUNN_ASC_KEY_ID"
[ -n "${TUNN_ASC_KEY_ISSUER:-}" ] || missing="$missing TUNN_ASC_KEY_ISSUER"
if [ -n "$missing" ]; then
	echo "release-ios: not releasing: unset:$missing"
	echo "release-ios: set the App Store Connect key (see scripts/release-ios.sh --help) to build and upload."
	exit 0
fi

# --- preflight --------------------------------------------------------------

# The key is only ever a file path here; its contents are never read or printed.
if [ ! -f "$TUNN_ASC_KEY_FILE" ]; then
	echo "release-ios: TUNN_ASC_KEY_FILE=$TUNN_ASC_KEY_FILE: not a file" >&2
	exit 1
fi

uploader=${TUNN_IOS_UPLOADER:-altool}
case "$uploader" in
altool | itms) ;;
*)
	echo "release-ios: TUNN_IOS_UPLOADER=$uploader: expected altool or itms" >&2
	exit 1
	;;
esac

# The archive needs Xcode. Refuse on anything that is not macOS so a Linux CI
# run cannot half-execute it. A dry run only prints, so it is allowed anywhere.
if [ "$dry_run" != 1 ]; then
	host=$("$uname" -s)
	if [ "$host" != Darwin ]; then
		echo "release-ios: this needs macOS and Xcode (uname -s is $host); refusing to run" >&2
		exit 1
	fi
fi

if ! command -v "$flutter" >/dev/null 2>&1; then
	echo "release-ios: flutter not found on PATH" >&2
	exit 1
fi
if ! command -v "$xcrun" >/dev/null 2>&1; then
	echo "release-ios: xcrun not found on PATH (install the Xcode command line tools)" >&2
	exit 1
fi

skip_dial=${TUNN_IOS_SKIP_DIAL:-}
xcframework=$flutter_dir/ios/Frameworks/TunnDial.xcframework
# A dry run does not build, so it does not require the built engine.
if [ "$skip_dial" != 1 ] && [ "$dry_run" != 1 ]; then
	if [ ! -e "$xcframework" ]; then
		echo "release-ios: $xcframework: missing (run \`make dial-lib-ios\`)" >&2
		exit 1
	fi
fi

# --- version ----------------------------------------------------------------

pubspec_version=$(sed -n 's/^version:[[:space:]]*//p' "$flutter_dir/pubspec.yaml" | head -n 1)
name=${TUNN_IOS_BUILD_NAME:-$(printf '%s' "$pubspec_version" | cut -d+ -f1)}
number=${TUNN_IOS_BUILD_NUMBER:-$("$git" -C "$root" rev-list --count HEAD)}

case "$name" in
'' | *[!0-9.]*)
	echo "release-ios: build name '$name' is not numeric" >&2
	exit 1
	;;
esac
case "$number" in
'' | *[!0-9]*)
	echo "release-ios: build number '$number' is not numeric" >&2
	exit 1
	;;
esac

echo "release-ios: releasing $name ($number)"

# --- staging dir ------------------------------------------------------------

tmp=$(mktemp -d "${TMPDIR:-/tmp}/release-ios.XXXXXX")
trap 'rm -rf "$tmp"' EXIT

run() {
	if [ "$dry_run" = 1 ]; then
		echo "release-ios: DRY_RUN: $*"
		return 0
	fi
	"$@"
}

# (cd <dir> && <cmd...>): the Make/Flutter steps must run from their own cwd.
run_in() {
	dir=$1
	shift
	if [ "$dry_run" = 1 ]; then
		echo "release-ios: DRY_RUN: (cd $dir && $*)"
		return 0
	fi
	(cd "$dir" && "$@")
}

# --- embedded dial engine ---------------------------------------------------

if [ "$skip_dial" != 1 ]; then
	run_in "$root" "$make" dial-lib-ios
fi

# --- archive + export -------------------------------------------------------

# `flutter build ipa` runs `xcodebuild archive` then `-exportArchive` with the
# given ExportOptions.plist (manageAppVersionAndBuildNumber=false keeps Xcode
# from rewriting the version we just printed; destination=export keeps it from
# uploading, so the upload below is this script's own step).
build_log=$tmp/build.log
if ! run_in "$flutter_dir" "$flutter" build ipa --release \
	--build-name="$name" \
	--build-number="$number" \
	--export-options-plist="$plist" >"$build_log" 2>&1; then
	echo "release-ios: flutter build ipa failed; tail of its output:" >&2
	tail -n 40 "$build_log" >&2
	exit 1
fi
if [ "$dry_run" = 1 ]; then
	# run_in printed the command into the log; echo it back.
	cat "$build_log"
	ipa=$flutter_dir/build/ios/ipa/Runner.ipa
else
	# Exactly one .ipa must have been exported.
	ipa=
	found=0
	for f in "$flutter_dir"/build/ios/ipa/*.ipa; do
		[ -f "$f" ] || continue
		ipa=$f
		found=$((found + 1))
	done
	if [ "$found" != 1 ]; then
		echo "release-ios: expected exactly one .ipa under $flutter_dir/build/ios/ipa, found $found; tail of the build output:" >&2
		tail -n 40 "$build_log" >&2
		exit 1
	fi
	echo "release-ios: exported $ipa"
fi

# --- upload -----------------------------------------------------------------

# Both uploaders look the .p8 up *by file name* in search paths that include
# ~/.appstoreconnect/private_keys/, so unless it already sits there under the
# name they expect, stage a 0600 copy. Its contents are never read or printed.
key_base=$(basename "$TUNN_ASC_KEY_FILE")
key_want="AuthKey_${TUNN_ASC_KEY_ID}.p8"
key_dir=$(cd "$(dirname "$TUNN_ASC_KEY_FILE")" && pwd)
home=${HOME:-}
in_search_path=0
if [ -n "$home" ]; then
	case "$key_dir/" in
	"$home/.appstoreconnect/private_keys/" | "$home/private_keys/" | "$home/.private_keys/")
		in_search_path=1
		;;
	esac
fi
if [ "$key_base" != "$key_want" ] || [ "$in_search_path" != 1 ]; then
	if [ -z "$home" ]; then
		echo "release-ios: HOME is unset; cannot stage $key_want for the uploader" >&2
		exit 1
	fi
	stage="$home/.appstoreconnect/private_keys/$key_want"
	if [ "$dry_run" = 1 ]; then
		echo "release-ios: DRY_RUN: install -m 0600 $TUNN_ASC_KEY_FILE $stage"
	else
		mkdir -p "$home/.appstoreconnect/private_keys"
		cp "$TUNN_ASC_KEY_FILE" "$stage"
		chmod 0600 "$stage"
		echo "release-ios: staged $key_want at $stage (mode 0600)"
	fi
fi

case "$uploader" in
altool)
	run "$xcrun" altool --upload-app --type ios -f "$ipa" \
		--apiKey "$TUNN_ASC_KEY_ID" \
		--apiIssuer "$TUNN_ASC_KEY_ISSUER"
	;;
itms)
	run "$xcrun" iTMSTransporter -m upload -assetFile "$ipa" \
		-apiKey "$TUNN_ASC_KEY_ID" \
		-apiIssuer "$TUNN_ASC_KEY_ISSUER" \
		-v informational
	;;
esac

# --- done -------------------------------------------------------------------

echo "release-ios: uploaded $name ($number) to App Store Connect; it shows as *Processing* in TestFlight first."
if [ -n "$app_id" ]; then
	echo "release-ios: https://appstoreconnect.apple.com/apps/$app_id/testflight/ios"
else
	echo "release-ios: set TUNN_IOS_APP_ID to print a direct TestFlight link"
fi
