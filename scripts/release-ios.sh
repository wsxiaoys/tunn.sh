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
# Signing has two paths, chosen by TUNN_IOS_PROFILE_NAME:
#   * unset — `flutter build ipa` signs through this Mac's Xcode account
#     (automatic signing, team from the gitignored
#     ios/Flutter/Signing.xcconfig). Correct when Xcode is signed in to the team.
#   * set   — the named App Store profile is resolved-or-created through the App
#     Store Connect API key and installed into
#     ~/Library/MobileDevice/Provisioning Profiles/, the archive is forced to
#     manual signing via a generated flutter/ios/Flutter/ReleaseSigning.xcconfig
#     (removed on exit), and the export is driven by a generated
#     signingStyle=manual plist. This needs **no Xcode Apple-ID login**: the API
#     key alone is enough, and an App Manager key can create profiles — it only
#     cannot use *cloud-managed* distribution certificates, which is exactly
#     what breaks the automatic path on a Mac whose Xcode has no signed-in
#     account.
#
# Two traps this works around, both of which bit the first TestFlight upload
# (1.4.14 / build 424):
#   * a homebrew `rsync` earlier on PATH makes Xcode's IPA copy step fail
#     `Copy failed` / `rsync error: syntax or usage error (code 1) ... [server=3.5.2]`
#     — so every Xcode step runs with /usr/bin ahead on PATH;
#   * the automatic export fails `No Accounts` / `No profiles for '…' were found`
#     on a Mac whose Xcode has no signed-in account — hence the manual path above.
#
# Usage:
#   TUNN_ASC_KEY_FILE=/path/AuthKey_ABCDEFGHIJ.p8 \
#   TUNN_ASC_KEY_ID=ABCDEFGHIJ \
#   TUNN_ASC_KEY_ISSUER=00000000-0000-0000-0000-000000000000 \
#     scripts/release-ios.sh
#
#   TUNN_ASC_KEY_FILE=... TUNN_ASC_KEY_ID=... TUNN_ASC_KEY_ISSUER=... \
#   TUNN_IOS_PROFILE_NAME='My App Store' scripts/release-ios.sh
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
#   TUNN_IOS_PROFILE_NAME the App Store provisioning profile to sign with. When
#                         set, the manual-signing path above is taken and the
#                         profile is resolved-or-created with the API key. An
#                         operator value: unset by default, never committed.
#   TUNN_IOS_PROFILE_UUID optional; when set, the profile installed under that
#                         UUID is verified against TUNN_IOS_PROFILE_NAME instead
#                         of resolving the profile by name.
#   TUNN_IOS_NSE_PROFILE_NAME optional; the App Store provisioning profile for
#                         the NotificationService extension
#                         (<bundle>.NotificationService). When set alongside
#                         TUNN_IOS_PROFILE_NAME, it is resolved-or-created and
#                         written as a second entry in provisioningProfiles.
#   TUNN_IOS_NSE_PROFILE_UUID optional; when set, the profile installed under
#                         that UUID is verified against TUNN_IOS_NSE_PROFILE_NAME
#                         instead of resolving the NSE profile by name.
#   TUNN_IOS_LA_PROFILE_NAME optional; the App Store provisioning profile for
#                         the TunnLiveActivity extension (<bundle>.LiveActivity).
#                         When set alongside TUNN_IOS_PROFILE_NAME, it is
#                         resolved-or-created and written in provisioningProfiles.
#   TUNN_IOS_LA_PROFILE_UUID optional; when set, the profile installed under
#                         that UUID is verified against TUNN_IOS_LA_PROFILE_NAME
#                         instead of resolving the LiveActivity profile by name.
#   TUNN_IOS_SE_PROFILE_NAME optional; the App Store provisioning profile for
#                         the TunnShareExtension (<bundle>.ShareExtension).
#                         When set alongside TUNN_IOS_PROFILE_NAME, it is
#                         resolved-or-created and written in provisioningProfiles.
#   TUNN_IOS_SE_PROFILE_UUID optional; when set, the profile installed under
#                         that UUID is verified against TUNN_IOS_SE_PROFILE_NAME
#                         instead of resolving the ShareExtension profile by name.
#   TUNN_IOS_PT_PROFILE_NAME optional; the App Store provisioning profile for
#                         the PacketTunnel extension (<bundle>.PacketTunnel).
#                         When set alongside TUNN_IOS_PROFILE_NAME, it is
#                         resolved-or-created and written in provisioningProfiles.
#   TUNN_IOS_PT_PROFILE_UUID optional; when set, the profile installed under
#                         that UUID is verified against TUNN_IOS_PT_PROFILE_NAME
#                         instead of resolving the PacketTunnel profile by name.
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
#   FLUTTER, XCRUN, MAKE, GIT, UNAME, PYTHON  override the tools taken from PATH.
set -eu

usage() {
	cat <<'EOF'
Build the Flutter iOS app, export an App Store .ipa and upload it to TestFlight.

Usage:
  TUNN_ASC_KEY_FILE=... TUNN_ASC_KEY_ID=... TUNN_ASC_KEY_ISSUER=... \
    scripts/release-ios.sh
  TUNN_IOS_PROFILE_NAME='My App Store' scripts/release-ios.sh
  scripts/release-ios.sh --help

With any of TUNN_ASC_KEY_FILE / TUNN_ASC_KEY_ID / TUNN_ASC_KEY_ISSUER unset the
script prints a notice and exits 0, so a build without the key stays green.
This is an operator-local step: the App Store Connect key is only ever a *path*
in the environment, never committed to the tree.

It must run on macOS with Xcode (the archive needs it); on any other host it
exits 1 before doing anything — unless DRY_RUN=1, which only prints and is
therefore allowed anywhere. The release needs **no Xcode Apple-ID login**: with
TUNN_IOS_PROFILE_NAME set the signing profile comes from the App Store Connect
API key, not from a signed-in account.

Environment:
  TUNN_ASC_KEY_FILE      path to the App Store Connect API private key
                         (AuthKey_<KEY_ID>.p8). Required; never its contents.
  TUNN_ASC_KEY_ID        the API key id. Required.
  TUNN_ASC_KEY_ISSUER    the API issuer UUID. Required.
  TUNN_IOS_PROFILE_NAME  the App Store provisioning profile to sign with. When
                         set, the profile is resolved-or-created with the API
                         key (POST /v1/profiles) and installed into
                         ~/Library/MobileDevice/Provisioning Profiles/, the
                         archive is forced to manual signing via a generated
                         flutter/ios/Flutter/ReleaseSigning.xcconfig (removed on
                         exit), and the export runs with signingStyle=manual. An
                         operator value; unset by default, never committed. When
                         unset, `flutter build ipa` signs automatically through
                         this Mac's Xcode account, as before.
  TUNN_IOS_PROFILE_UUID  optional; when set, the profile already installed under
                         this UUID is verified against TUNN_IOS_PROFILE_NAME
                         instead of resolving the profile by name.
  TUNN_IOS_NSE_PROFILE_NAME  optional; the App Store provisioning profile for
                         the NotificationService extension
                         (<bundle>.NotificationService). When set alongside
                         TUNN_IOS_PROFILE_NAME, it is resolved-or-created and
                         added as a second entry in the manual export plist.
  TUNN_IOS_NSE_PROFILE_UUID  optional; when set, the profile already installed
                         under this UUID is verified against
                         TUNN_IOS_NSE_PROFILE_NAME instead of resolving by name.
  TUNN_IOS_LA_PROFILE_NAME  optional; the App Store provisioning profile for
                         the TunnLiveActivity extension (<bundle>.LiveActivity).
                         When set alongside TUNN_IOS_PROFILE_NAME, it is
                         resolved-or-created and added to the manual export plist.
  TUNN_IOS_LA_PROFILE_UUID  optional; when set, the profile already installed
                         under this UUID is verified against
                         TUNN_IOS_LA_PROFILE_NAME instead of resolving by name.
  TUNN_IOS_SE_PROFILE_NAME  optional; the App Store provisioning profile for
                         the TunnShareExtension (<bundle>.ShareExtension).
                         When set alongside TUNN_IOS_PROFILE_NAME, it is
                         resolved-or-created and added to the manual export plist.
  TUNN_IOS_SE_PROFILE_UUID  optional; when set, the profile already installed
                         under this UUID is verified against
                         TUNN_IOS_SE_PROFILE_NAME instead of resolving by name.
  TUNN_IOS_PT_PROFILE_NAME  optional; the App Store provisioning profile for
                         the PacketTunnel extension (<bundle>.PacketTunnel).
                         When set alongside TUNN_IOS_PROFILE_NAME, it is
                         resolved-or-created and added to the manual export plist.
  TUNN_IOS_PT_PROFILE_UUID  optional; when set, the profile already installed
                         under this UUID is verified against
                         TUNN_IOS_PT_PROFILE_NAME instead of resolving by name.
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

  FLUTTER, XCRUN, MAKE, GIT, UNAME, PYTHON  override the tools taken from PATH.

Signing: with TUNN_IOS_PROFILE_NAME unset both archive and export rely on this
Mac's Xcode being signed in to the Apple Developer team in
ios/Flutter/Signing.xcconfig. Set TUNN_IOS_PROFILE_NAME (and optionally
TUNN_IOS_NSE_PROFILE_NAME / TUNN_IOS_LA_PROFILE_NAME / TUNN_IOS_SE_PROFILE_NAME /
TUNN_IOS_PT_PROFILE_NAME) to force manual signing for both the archive (via a
generated, gitignored flutter/ios/Flutter/ReleaseSigning.xcconfig removed on
exit) and the export (via a generated manual plist), needing no Xcode login.
Either way the key authenticates the upload.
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
xcconfig=$flutter_dir/ios/Flutter
generated_signing=$xcconfig/ReleaseSigning.xcconfig
plist=$flutter_dir/ios/ExportOptions.plist

# The App Store Connect *app record* id, used only to print a direct TestFlight
# link at the end. It is an operator value: unset by default, never committed.
# It is NOT the bundle-id resource id — that belongs to the registered identifier
# and is a different object; the web UI addresses apps by the app record id.
app_id=${TUNN_IOS_APP_ID:-}

# The App Store profile to sign with. Unset takes the automatic Xcode path; when
# set, these are operator values and stay out of the tree.
profile_name=${TUNN_IOS_PROFILE_NAME:-}
profile_uuid=${TUNN_IOS_PROFILE_UUID:-}
nse_profile_name=${TUNN_IOS_NSE_PROFILE_NAME:-}
nse_profile_uuid=${TUNN_IOS_NSE_PROFILE_UUID:-}
la_profile_name=${TUNN_IOS_LA_PROFILE_NAME:-}
la_profile_uuid=${TUNN_IOS_LA_PROFILE_UUID:-}
se_profile_name=${TUNN_IOS_SE_PROFILE_NAME:-}
se_profile_uuid=${TUNN_IOS_SE_PROFILE_UUID:-}
pt_profile_name=${TUNN_IOS_PT_PROFILE_NAME:-}
pt_profile_uuid=${TUNN_IOS_PT_PROFILE_UUID:-}

# Where Xcode looks for installed provisioning profiles.
profile_dir="${HOME:-/tmp}/Library/MobileDevice/Provisioning Profiles"

flutter=${FLUTTER:-flutter}
xcrun=${XCRUN:-xcrun}
make=${MAKE:-make}
git=${GIT:-git}
uname=${UNAME:-uname}
python=${PYTHON:-python3}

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
# When skipping the dial engine rebuild on a real release, require the
# prebuilt xcframework to already be present (a normal run builds it below;
# a dry run does not build at all).
if [ "$skip_dial" = 1 ] && [ "$dry_run" != 1 ]; then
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
trap 'rm -rf "$tmp"; [ "$dry_run" = 1 ] || rm -f "$generated_signing"' EXIT

# /usr/bin must lead PATH for every Xcode step: a homebrew rsync ahead of it
# (/opt/homebrew/bin/rsync, 3.5.x) turns Xcode's IPA copy step into
# `Copy failed` / `rsync error: syntax or usage error (code 1) ... [server=3.5.2]`.
# Prefix rather than replace, so `flutter` (often outside /usr/bin) still
# resolves. This is scoped to the command, not the caller's environment.
run() {
	if [ "$dry_run" = 1 ]; then
		echo "release-ios: DRY_RUN: PATH=/usr/bin:\$PATH $*"
		return 0
	fi
	PATH="/usr/bin:$PATH" "$@"
}

# (cd <dir> && <cmd...>): the Make/Flutter steps must run from their own cwd.
run_in() {
	dir=$1
	shift
	if [ "$dry_run" = 1 ]; then
		echo "release-ios: DRY_RUN: (cd $dir && PATH=/usr/bin:\$PATH $*)"
		return 0
	fi
	(cd "$dir" && PATH="/usr/bin:$PATH" "$@")
}

# --- signing ----------------------------------------------------------------

# The app bundle id: SigningDefaults.xcconfig's default, overridden by the
# gitignored Signing.xcconfig when it sets one (the #include order in
# Debug/Release.xcconfig makes the latter win). The bundle id is not an operator
# value — it is committed — but it must match what the archive is built with.
read_bundle_id() {
	{
		for f in "$xcconfig/SigningDefaults.xcconfig" "$xcconfig/Signing.xcconfig"; do
			[ -f "$f" ] || continue
			sed -n 's/^[[:space:]]*TUNN_BUNDLE_ID[[:space:]]*=[[:space:]]*\([^[:space:]]*\).*$/\1/p' "$f"
		done
	} | tail -n 1
}

# Write the signingStyle=manual export plist to $1, mapping bundle id $2 to the
# profile named $3 (and optionally NSE bundle id $4 -> $5, LiveActivity bundle
# id $6 -> $7, ShareExtension bundle id $8 -> $9). Generated at run time into
# flutter/build/ios/ (gitignored) because profile names are operator values that
# must not be committed; flutter/ios/ExportOptions.plist stays the automatic
# variant.
write_manual_plist() {
	out_plist=$1
	app_bundle=$2
	app_profile=$3
	ext_bundle=${4:-}
	ext_profile=${5:-}
	la_bundle=${6:-}
	la_profile=${7:-}
	se_bundle=${8:-}
	se_profile=${9:-}
	pt_bundle=${10:-}
	pt_profile=${11:-}
	parent=$(dirname "$out_plist")
	mkdir -p "$parent"
	{
		cat <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>method</key>
	<string>app-store-connect</string>
	<key>signingStyle</key>
	<string>manual</string>
	<key>provisioningProfiles</key>
	<dict>
		<key>$app_bundle</key>
		<string>$app_profile</string>
EOF
		if [ -n "$ext_bundle" ] && [ -n "$ext_profile" ]; then
			cat <<EOF
		<key>$ext_bundle</key>
		<string>$ext_profile</string>
EOF
		fi
		if [ -n "$la_bundle" ] && [ -n "$la_profile" ]; then
			cat <<EOF
		<key>$la_bundle</key>
		<string>$la_profile</string>
EOF
		fi
		if [ -n "$se_bundle" ] && [ -n "$se_profile" ]; then
			cat <<EOF
		<key>$se_bundle</key>
		<string>$se_profile</string>
EOF
		fi
		if [ -n "$pt_bundle" ] && [ -n "$pt_profile" ]; then
			cat <<EOF
		<key>$pt_bundle</key>
		<string>$pt_profile</string>
EOF
		fi
		cat <<'EOF'
	</dict>
	<key>uploadSymbols</key>
	<true/>
	<key>manageAppVersionAndBuildNumber</key>
	<false/>
	<key>destination</key>
	<string>export</string>
</dict>
</plist>
EOF
	} > "$out_plist"
}

# Resolve-or-create the App Store profile for bundle id $3 named $2 with the App
# Store Connect API key and write its content to $1; print the profile UUID on
# success. App Manager scope can create profiles (POST /v1/profiles) — it only
# cannot use cloud-managed distribution certificates, which is why this path
# exists. The key is only ever a path in the environment; the program below
# never prints it.
fetch_profile() {
	"$python" - "$1" "$2" "$3" "${4:-}" "${5:-TUNN_IOS_PROFILE_UUID}" <<'PY'
import base64, json, os, subprocess, sys, time, urllib.error, urllib.request
from urllib.parse import urlencode

out, name, bundle_id, uuid_hint, uuid_env = sys.argv[1:6]
api = "https://api.appstoreconnect.apple.com/v1"
key_id = os.environ["TUNN_ASC_KEY_ID"]
issuer = os.environ["TUNN_ASC_KEY_ISSUER"]
key_file = os.environ["TUNN_ASC_KEY_FILE"]


def die(message):
    sys.stderr.write("release-ios: " + message + "\n")
    raise SystemExit(1)


def b64url(data):
    return base64.urlsafe_b64encode(data).rstrip(b"=")


def read_len(data, i):
    size = data[i]
    i += 1
    if size < 0x80:
        return size, i
    count = size & 0x7F
    return int.from_bytes(data[i:i + count], "big"), i + count


def read_int(data, i):
    if data[i] != 0x02:
        die("openssl returned a signature that is not DER ECDSA")
    i += 1
    size, i = read_len(data, i)
    return data[i:i + size].lstrip(b"\x00").rjust(32, b"\x00"), i + size


def der_to_raw(der):
    # openssl emits a DER ECDSA signature; JWT ES256 wants raw r||s.
    if not der or der[0] != 0x30:
        die("openssl returned a signature that is not DER ECDSA")
    i = 1
    _, i = read_len(der, i)
    r, i = read_int(der, i)
    s, i = read_int(der, i)
    return r + s


def api_token():
    now = int(time.time())
    header = b64url(json.dumps({"alg": "ES256", "kid": key_id, "typ": "JWT"}, separators=(",", ":")).encode())
    claims = b64url(json.dumps({"iss": issuer, "iat": now, "exp": now + 900, "aud": "appstoreconnect-v1"}, separators=(",", ":")).encode())
    signed = header + b"." + claims
    proc = subprocess.run(["openssl", "dgst", "-sha256", "-sign", key_file],
                          input=signed, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    if proc.returncode != 0:
        die("openssl could not sign the API token: " + proc.stderr.decode(errors="replace").strip())
    return (signed + b"." + b64url(der_to_raw(proc.stdout))).decode()


token = api_token()


def call(method, path, params=None, body=None):
    url = api + path
    if params:
        url += "?" + urlencode(params, doseq=True)
    data = json.dumps(body).encode() if body is not None else None
    request = urllib.request.Request(url, data=data, method=method)
    request.add_header("Authorization", "Bearer " + token)
    if data is not None:
        request.add_header("Content-Type", "application/json")
    try:
        with urllib.request.urlopen(request, timeout=60) as response:
            return json.loads(response.read().decode())
    except urllib.error.HTTPError as error:
        detail = error.read().decode(errors="replace").strip()[:600]
        die("App Store Connect API %s %s -> %s: %s" % (method, path, error.code, detail))


bundle = call("GET", "/bundleIds", {"filter[identifier]": bundle_id, "limit": 200})
ids = [b["id"] for b in bundle.get("data", []) if b["attributes"].get("identifier") == bundle_id]
if not ids:
    die("no bundle id '%s' is registered to this App Store Connect team" % bundle_id)
bundle_resource = ids[0]

profile = None
listed = call("GET", "/profiles", {"filter[name]": name, "include": "bundleId", "limit": 200})
for item in listed.get("data", []):
    if item["attributes"].get("profileType") != "IOS_APP_STORE":
        continue
    related = item.get("relationships", {}).get("bundleId", {}).get("data") or {}
    if related.get("id") not in (None, bundle_resource):
        continue
    profile = item
    break

if profile is None:
    certs = call("GET", "/certificates", {"filter[certificateType]": "DISTRIBUTION", "limit": 200}).get("data", [])
    if not certs:
        die("no Apple Distribution certificate on this team to sign '%s'" % name)
    cert = max(certs, key=lambda c: c["attributes"].get("expirationDate") or "")
    profile = call("POST", "/profiles", body={"data": {
        "type": "profiles",
        "attributes": {"name": name, "profileType": "IOS_APP_STORE"},
        "relationships": {
            "bundleId": {"data": {"type": "bundleIds", "id": bundle_resource}},
            "certificates": {"data": [{"type": "certificates", "id": cert["id"]}]},
        },
    }})["data"]

attributes = profile["attributes"]
uuid = attributes.get("uuid") or ""
if uuid_hint and uuid and uuid != uuid_hint:
    die("profile '%s' has UUID %s, not %s=%s" % (name, uuid, uuid_env, uuid_hint))
content = attributes.get("profileContent")
if not content:
    die("profile '%s' (%s) carries no content" % (name, profile["id"]))
with open(out, "wb") as handle:
    handle.write(base64.b64decode(content))
sys.stderr.write("release-ios: resolved profile '%s' %s (%s)\n" % (name, profile["id"], uuid))
print(uuid)
PY
}

# Resolve-or-create the profile $1 for bundle id $2 (optional UUID hint $3,
# env var name $4) and install it where Xcode looks for it.
install_profile() {
	p_name=$1
	p_bundle=$2
	p_uuid=${3:-}
	p_uuid_env=${4:-TUNN_IOS_PROFILE_UUID}
	if [ "$dry_run" = 1 ]; then
		echo "release-ios: DRY_RUN: resolve-or-create the App Store profile '$p_name' for '$p_bundle' with the API key and install it into '$profile_dir'"
		return 0
	fi
	if ! command -v "$python" >/dev/null 2>&1; then
		echo "release-ios: $python not found on PATH (needed to reach App Store Connect)" >&2
		exit 1
	fi
	raw=$tmp/profile.mobileprovision
	if ! uuid=$(fetch_profile "$raw" "$p_name" "$p_bundle" "$p_uuid" "$p_uuid_env"); then
		echo "release-ios: could not resolve or create the provisioning profile '$p_name'" >&2
		exit 1
	fi
	if [ -z "$uuid" ]; then
		echo "release-ios: the profile API returned no UUID for '$p_name'" >&2
		exit 1
	fi
	mkdir -p "$profile_dir"
	cp "$raw" "$profile_dir/$uuid.mobileprovision"
	echo "release-ios: installed profile '$p_name' ($uuid) into $profile_dir"
}

# Pin a profile by UUID instead of resolving it by name: verify the installed
# profile at $2 really is the named profile $1 (env var name $3).
use_installed_profile() {
	p_name=$1
	p_uuid=$2
	p_uuid_env=${3:-TUNN_IOS_PROFILE_UUID}
	installed=$profile_dir/$p_uuid.mobileprovision
	if [ "$dry_run" = 1 ]; then
		echo "release-ios: DRY_RUN: verify the profile installed at '$installed' is '$p_name'"
		return 0
	fi
	if [ ! -f "$installed" ]; then
		echo "release-ios: $p_uuid_env=$p_uuid: nothing installed at '$installed'" >&2
		echo "release-ios: unset $p_uuid_env to resolve-or-create '$p_name' with the API key" >&2
		exit 1
	fi
	security cms -D -i "$installed" > "$tmp/profile.plist" 2>/dev/null || true
	installed_name=$(plutil -extract Name raw "$tmp/profile.plist" 2>/dev/null || true)
	if [ "$installed_name" != "$p_name" ]; then
		echo "release-ios: the profile installed at '$installed' is '$installed_name', not '$p_name'" >&2
		exit 1
	fi
	echo "release-ios: using the installed profile '$p_name' ($p_uuid)"
}

# Xcode writes its own distribution log; flutter's summary ("No Accounts",
# "Copy failed") does not name the cause. Print the newest one's tail.
explain_export_failure() {
	for base in "${TMPDIR:-/tmp}" "${HOME:-/tmp}/Library/Developer/Xcode/DerivedData" "$flutter_dir/build"; do
		[ -d "$base" ] || continue
		dir=$(find "$base" -type d -name 'Runner_*.xcdistributionlogs' -exec stat -f '%m %N' {} + 2>/dev/null | sort -rn | head -n 1 | cut -d' ' -f2-)
		[ -n "$dir" ] || continue
		log=$(find "$dir" -type f -name 'IDEDistribution*.log' -exec stat -f '%m %N' {} + 2>/dev/null | sort -rn | head -n 1 | cut -d' ' -f2-)
		[ -n "$log" ] || continue
		echo "release-ios: tail of $log:" >&2
		tail -n 40 "$log" >&2
		return 0
	done
	echo "release-ios: no IDEDistribution log found to explain the export failure" >&2
}

# Write the gitignored ReleaseSigning.xcconfig to force manual signing for the
# archive pass. Removed on exit by the staging trap above.
# CODE_SIGN_STYLE = Manual is inert on its own (project.pbxproj's own setting
# overrides a base xcconfig) and is kept only to match intent;
# TUNN_CODE_SIGN_STYLE / TUNN_NSE_CODE_SIGN_STYLE / TUNN_LA_CODE_SIGN_STYLE /
# TUNN_SE_CODE_SIGN_STYLE are the keys that actually take effect, per target.
# Each extension's style follows its profile: omitting a profile leaves that
# extension on Xcode automatic signing rather than forcing Manual with an empty
# specifier.
write_signing_xcconfig() {
	app_profile=$1
	ext_profile=${2:-}
	la_profile=${3:-}
	se_profile=${4:-}
	pt_profile=${5:-}
	nse_style=Automatic
	if [ -n "$ext_profile" ]; then
		nse_style=Manual
	fi
	la_style=Automatic
	if [ -n "$la_profile" ]; then
		la_style=Manual
	fi
	se_style=Automatic
	if [ -n "$se_profile" ]; then
		se_style=Manual
	fi
	pt_style=Automatic
	if [ -n "$pt_profile" ]; then
		pt_style=Manual
	fi
	if [ "$dry_run" = 1 ]; then
		echo "release-ios: DRY_RUN: write $generated_signing (TUNN_CODE_SIGN_STYLE = Manual, CODE_SIGN_IDENTITY = Apple Distribution, TUNN_APP_PROFILE_SPECIFIER = $app_profile, TUNN_NSE_CODE_SIGN_STYLE = $nse_style, TUNN_NSE_PROFILE_SPECIFIER =${ext_profile:+ $ext_profile}, TUNN_LA_CODE_SIGN_STYLE = $la_style, TUNN_LA_PROFILE_SPECIFIER =${la_profile:+ $la_profile}, TUNN_SE_CODE_SIGN_STYLE = $se_style, TUNN_SE_PROFILE_SPECIFIER =${se_profile:+ $se_profile}, TUNN_PT_CODE_SIGN_STYLE = $pt_style, TUNN_PT_PROFILE_SPECIFIER =${pt_profile:+ $pt_profile})"
		return 0
	fi
	cat > "$generated_signing" <<EOF
// Generated by scripts/release-ios.sh for one archive run; removed when
// the run ends. Gitignored — do not commit, do not edit.
CODE_SIGN_STYLE = Manual
TUNN_CODE_SIGN_STYLE = Manual
CODE_SIGN_IDENTITY = Apple Distribution
TUNN_APP_PROFILE_SPECIFIER = $app_profile
TUNN_NSE_CODE_SIGN_STYLE = $nse_style
TUNN_NSE_PROFILE_SPECIFIER =${ext_profile:+ $ext_profile}
TUNN_LA_CODE_SIGN_STYLE = $la_style
TUNN_LA_PROFILE_SPECIFIER =${la_profile:+ $la_profile}
TUNN_SE_CODE_SIGN_STYLE = $se_style
TUNN_SE_PROFILE_SPECIFIER =${se_profile:+ $se_profile}
TUNN_PT_CODE_SIGN_STYLE = $pt_style
TUNN_PT_PROFILE_SPECIFIER =${pt_profile:+ $pt_profile}
EOF
}

# Remove any stale ReleaseSigning.xcconfig from a crashed earlier run so it can
# never silently force manual signing on the automatic path. A DRY_RUN touches
# nothing on disk, so it leaves the file alone.
[ "$dry_run" = 1 ] || rm -f "$generated_signing"

resolve_target_profile() {
	rtp_label=$1
	rtp_bundle=$2
	rtp_profile_name=$3
	rtp_profile_uuid=$4
	rtp_uuid_var=$5
	if [ -n "$rtp_label" ]; then
		echo "release-ios: signing: manual $rtp_label (profile '$rtp_profile_name' for '$rtp_bundle')"
	fi
	if [ -n "$rtp_profile_uuid" ]; then
		use_installed_profile "$rtp_profile_name" "$rtp_profile_uuid" "$rtp_uuid_var"
	else
		install_profile "$rtp_profile_name" "$rtp_bundle" "$rtp_profile_uuid" "$rtp_uuid_var"
	fi
}

if [ -n "$profile_name" ]; then
	echo "release-ios: signing: manual (profile '$profile_name')"
	bundle=$(read_bundle_id)
	if [ -z "$bundle" ]; then
		echo "release-ios: could not read TUNN_BUNDLE_ID (bundle id) from $xcconfig/SigningDefaults.xcconfig" >&2
		exit 1
	fi
	resolve_target_profile "" "$bundle" "$profile_name" "$profile_uuid" "TUNN_IOS_PROFILE_UUID"
	nse_bundle=
	if [ -n "$nse_profile_name" ]; then
		nse_bundle="${bundle}.NotificationService"
		resolve_target_profile "NSE" "$nse_bundle" "$nse_profile_name" "$nse_profile_uuid" "TUNN_IOS_NSE_PROFILE_UUID"
	fi
	la_bundle=
	if [ -n "$la_profile_name" ]; then
		la_bundle="${bundle}.LiveActivity"
		resolve_target_profile "LiveActivity" "$la_bundle" "$la_profile_name" "$la_profile_uuid" "TUNN_IOS_LA_PROFILE_UUID"
	fi
	se_bundle=
	if [ -n "$se_profile_name" ]; then
		se_bundle="${bundle}.ShareExtension"
		resolve_target_profile "ShareExtension" "$se_bundle" "$se_profile_name" "$se_profile_uuid" "TUNN_IOS_SE_PROFILE_UUID"
	fi
	pt_bundle=
	if [ -n "$pt_profile_name" ]; then
		pt_bundle="${bundle}.PacketTunnel"
		resolve_target_profile "PacketTunnel" "$pt_bundle" "$pt_profile_name" "$pt_profile_uuid" "TUNN_IOS_PT_PROFILE_UUID"
	fi
	plist=$flutter_dir/build/ios/ExportOptions.manual.plist
	write_manual_plist "$plist" "$bundle" "$profile_name" "$nse_bundle" "$nse_profile_name" "$la_bundle" "$la_profile_name" "$se_bundle" "$se_profile_name" "$pt_bundle" "$pt_profile_name"
	write_signing_xcconfig "$profile_name" "$nse_profile_name" "$la_profile_name" "$se_profile_name" "$pt_profile_name"
	echo "release-ios: signing: archive forced to manual ($generated_signing)"
else
	echo "release-ios: signing: automatic ($plist; set TUNN_IOS_PROFILE_NAME to sign through the API key instead)"
fi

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
	explain_export_failure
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

# --- engine export gate -----------------------------------------------------

# iOS resolves the embedded dial engine through DynamicLibrary.process(), i.e.
# dlsym against the *process image*'s export trie — never a dlopen'd library.
# Two separate things have to hold for that trie to carry the symbols:
#
#   * the linker must be told to export them (-Wl,-exported_symbols_list,
#     …/Runner/tunn-exports.txt); `-Wl,-u,<sym>` only roots a symbol so it is
#     kept, and for a main executable ld64 does not export it by default;
#   * the archive's Install step must not strip them away again — Xcode's
#     Release strip style is `all`, a full `strip` that empties the main
#     executable's symbol table after linking, so the Runner target sets
#     `STRIP_STYLE = non-global`.
#
# `flutter build ios --release` never strips, so a device/simulator run looks
# fine while the uploaded build resolves nothing: every browse shows "Browsing
# is unavailable" and the Terminal silently falls back to the relay bastion.
# Refuse to upload such a binary.
engine_bin=$flutter_dir/build/ios/archive/Runner.xcarchive/Products/Applications/Runner.app/Runner
exports_src=$root/cmd/libtunn/export.go
if [ ! -f "$exports_src" ]; then
	echo "release-ios: $exports_src: missing (cannot determine expected FFI exports)" >&2
	exit 1
fi
exported_symbols=$(sed -n 's|^//export[[:space:]]\{1,\}\([A-Za-z_][A-Za-z0-9_]*\)[[:space:]]*$|\1|p' "$exports_src" | LC_ALL=C sort)
if [ -z "$exported_symbols" ]; then
	echo "release-ios: no //export symbols found in $exports_src" >&2
	exit 1
fi
dyld_info_cmd="$xcrun dyld_info -exports $engine_bin"

if [ "$dry_run" = 1 ]; then
	echo "release-ios: DRY_RUN: $dyld_info_cmd"
else
	engine_exports=$("$xcrun" dyld_info -exports "$engine_bin") || {
		echo "release-ios: $dyld_info_cmd: failed" >&2
		exit 1
	}
	engine_missing=
	for sym in $exported_symbols; do
		printf '%s\n' "$engine_exports" | grep -qE "[[:space:]]_${sym}$" ||
			engine_missing="$engine_missing $sym"
	done
	if [ -n "$engine_missing" ]; then
		echo "release-ios: the embedded dial engine is not exported from $engine_bin; missing:$engine_missing" >&2
		echo "release-ios: the archive must export the symbols the engine is resolved by, not merely link them (see ios/Runner/tunn-exports.txt and the Runner target's STRIP_STYLE)." >&2
		echo "release-ios: inspect with: $dyld_info_cmd" >&2
		exit 1
	fi
	echo "release-ios: the embedded dial engine is exported from $engine_bin"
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
		install -m 0600 "$TUNN_ASC_KEY_FILE" "$stage"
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
