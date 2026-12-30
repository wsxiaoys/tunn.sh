#!/bin/sh
# Stub harness for scripts/release-ios.sh. There is no `flutter test` runner
# for it — run it directly:
#
#   sh flutter/tool/test_release_ios.sh
#
# It stubs flutter/xcrun/make/git on PATH (each logging its argv) and drives
# release-ios.sh in DRY_RUN, so the whole release command line can be asserted
# on a host with no Xcode. The only part it cannot prove is the real archive and
# upload, which is manual and needs the Mac (see scripts/release-ios.sh --help).
set -eu

# The operator environment must not leak in. release-ios.sh reads a set of TUNN_*
# variables plus tool overrides, and a shell that has `. ~/.tunn-release.env`
# sourced — the release Mac, and any agent session that staged a release — makes
# the script take the manual-signing path, so the automatic-path cases below fail
# and the suite reports failures that say nothing about the tree. Unset them all;
# every case sets what it needs explicitly.
for v in TUNN_ASC_KEY_FILE TUNN_ASC_KEY_ID TUNN_ASC_KEY_ISSUER TUNN_IOS_APP_ID \
	TUNN_IOS_PROFILE_NAME TUNN_IOS_PROFILE_UUID \
	TUNN_IOS_NSE_PROFILE_NAME TUNN_IOS_NSE_PROFILE_UUID \
	TUNN_IOS_LA_PROFILE_NAME TUNN_IOS_LA_PROFILE_UUID \
	TUNN_IOS_SE_PROFILE_NAME TUNN_IOS_SE_PROFILE_UUID \
	TUNN_IOS_PT_PROFILE_NAME TUNN_IOS_PT_PROFILE_UUID TUNN_IOS_UPLOADER \
	TUNN_IOS_BUILD_NAME TUNN_IOS_BUILD_NUMBER TUNN_IOS_SKIP_DIAL DRY_RUN \
	FLUTTER XCRUN MAKE GIT UNAME PYTHON; do
	unset "$v"
done

repo=$(cd "$(dirname "$0")/../.." && pwd)
script=$repo/scripts/release-ios.sh
work=$(mktemp -d "${TMPDIR:-/tmp}/test-release-ios.XXXXXX")
trap 'rm -rf "$work"' EXIT

bins=$work/bin
log=$work/argv.log
mkdir -p "$bins"
: > "$log"

fails=0
ok() { echo "ok: $1"; }
bad() {
	echo "FAIL: $1" >&2
	fails=$((fails + 1))
}

want() {
	if grep -q -- "$1" "$log"; then ok "$2"; else bad "$2 (missing: $1)"; fi
}

# --- PATH stubs, each logging its argv --------------------------------------

for tool in flutter xcrun make; do
	cat > "$bins/$tool" <<'EOF'
#!/bin/sh
printf '%s\n' "$0 $*" >> "$TUNN_TEST_LOG"
EOF
	chmod +x "$bins/$tool"
done
# The build number comes from `git rev-list --count HEAD`; the stub answers it.
cat > "$bins/git" <<'EOF'
#!/bin/sh
printf '%s\n' "$0 $*" >> "$TUNN_TEST_LOG"
case "$*" in
*rev-list*) echo 42 ;;
esac
EOF
chmod +x "$bins/git"

# The App Store Connect key: a real readable file, already sitting in one of the
# uploaders' search paths under the name they expect, so no copy is staged.
#
# $work is under $TMPDIR, which macOS points at the /var -> /private/var symlink
# tree. release-ios.sh resolves the key's directory with `cd "$(dirname …)" && pwd`
# before comparing it against HOME's search paths, so hand it a HOME that is
# already resolved: with an unresolved HOME, /private/var/... never matches
# /var/... and the in-place key looks out-of-place, which is not the decision
# under test. Resolving here leaves release-ios.sh's search-path test — "the key
# already sits in one of the uploader's paths, so no copy is staged" — exactly as
# written. On a host without a symlinked $TMPDIR this is a no-op.
home=$work/home
mkdir -p "$home"
home=$(cd "$home" && pwd)
keyid=ABCDEFGHIJ
issuer=00000000-0000-0000-0000-000000000000
keydir=$home/.appstoreconnect/private_keys
mkdir -p "$keydir"
keyfile=$keydir/AuthKey_$keyid.p8
printf 'placeholder\n' > "$keyfile"

# An app record id: a placeholder, so the printed URL is asserted against the
# value the script was given rather than a committed operator value.
test_app_id=1000000000

# --- 1. --help --------------------------------------------------------------

if sh "$script" --help > "$work/help.out" 2>&1; then
	ok "release-ios.sh --help exits 0"
else
	bad "release-ios.sh --help exits non-zero"
fi
for v in TUNN_ASC_KEY_FILE TUNN_ASC_KEY_ID TUNN_ASC_KEY_ISSUER TUNN_IOS_UPLOADER \
	TUNN_IOS_BUILD_NAME TUNN_IOS_BUILD_NUMBER TUNN_IOS_SKIP_DIAL TUNN_IOS_APP_ID \
	TUNN_IOS_PROFILE_NAME TUNN_IOS_PROFILE_UUID \
	TUNN_IOS_NSE_PROFILE_NAME TUNN_IOS_NSE_PROFILE_UUID \
	TUNN_IOS_LA_PROFILE_NAME TUNN_IOS_LA_PROFILE_UUID \
	TUNN_IOS_SE_PROFILE_NAME TUNN_IOS_SE_PROFILE_UUID \
	TUNN_IOS_PT_PROFILE_NAME TUNN_IOS_PT_PROFILE_UUID \
	DRY_RUN altool itms; do
	if grep -q "$v" "$work/help.out"; then ok "help documents $v"; else bad "help omits $v"; fi
done

# --- 2. no-op with TUNN_ASC_* unset -----------------------------------------

if env -u TUNN_ASC_KEY_FILE -u TUNN_ASC_KEY_ID -u TUNN_ASC_KEY_ISSUER \
	sh "$script" > "$work/noop.out" 2>&1; then
	ok "unset TUNN_ASC_* is a no-op that exits 0"
else
	bad "unset TUNN_ASC_* did not exit 0"
fi
if grep -q "not releasing" "$work/noop.out"; then
	ok "no-op prints the notice"
else
	bad "no-op did not print the notice"
fi

# --- 3. a missing key file is fatal and names the path ----------------------

if TUNN_ASC_KEY_FILE=$work/does-not-exist.p8 TUNN_ASC_KEY_ID=$keyid \
	TUNN_ASC_KEY_ISSUER=$issuer sh "$script" > "$work/missing.out" 2>&1; then
	bad "a missing TUNN_ASC_KEY_FILE still exited 0"
else
	ok "a missing TUNN_ASC_KEY_FILE exits non-zero"
fi
if grep -q "$work/does-not-exist.p8" "$work/missing.out"; then
	ok "the missing-key failure names the path"
else
	bad "the missing-key failure does not name the path"
fi

# --- 4. DRY_RUN with stubs: assert the whole command line -------------------

if TUNN_TEST_LOG=$log HOME=$home \
	TUNN_ASC_KEY_FILE=$keyfile TUNN_ASC_KEY_ID=$keyid TUNN_ASC_KEY_ISSUER=$issuer \
	TUNN_IOS_APP_ID=$test_app_id DRY_RUN=1 PATH=$bins:$PATH \
	sh "$script" > "$work/dryrun.out" 2>&1; then
	ok "DRY_RUN run exits 0"
else
	bad "DRY_RUN run exited non-zero"
fi
# Merge the DRY_RUN transcript into the argv log: release-ios.sh prints every
# command it would run, and the stubs log the ones it actually invokes.
cat "$work/dryrun.out" >> "$log"

name=$(sed -n 's/^version:[[:space:]]*//p' "$repo/flutter/pubspec.yaml" | head -n 1 | cut -d+ -f1)
want "releasing $name (42)" "prints the release version"
want "build ipa" "invokes flutter build ipa"
want "--release" "builds in release mode"
want "--build-name=$name" "build name is the pubspec version"
want "--build-number=42" "build number is git rev-list --count HEAD"
want "--export-options-plist=/" "export options plist is absolute"
want "ExportOptions.plist" "export options is the ios plist"
want "signing: automatic" "says the automatic signing path was taken"
want "--export-options-plist=$repo/flutter/ios/ExportOptions.plist" "automatic signing uses the committed ios plist"
# (a) The Xcode steps must put /usr/bin ahead on PATH: a homebrew rsync earlier
# on PATH turns Xcode's IPA copy step into `Copy failed`.
if grep "flutter build ipa" "$log" | grep -q "PATH=/usr/bin:"; then
	ok "the archive runs with /usr/bin ahead on PATH"
else
	bad "the archive invocation does not put /usr/bin ahead on PATH"
fi
want "--apiKey $keyid" "upload passes --apiKey"
want "--apiIssuer $issuer" "upload passes --apiIssuer"
want "appstoreconnect.apple.com/apps/$test_app_id/testflight/ios" "prints the TestFlight URL for TUNN_IOS_APP_ID"
want "dyld_info -exports" "DRY_RUN prints the engine export check"
if grep -q "appstoreconnect/private_keys" "$log"; then
	bad "staged a key copy even though the key was already in a search path"
else
	ok "does not stage a key copy when the key is already in place"
fi

# --- 4b. a key outside the search paths is staged a 0600 copy ----------------

keyid2=KLMNOPQRST
elsewhere=$work/elsewhere
mkdir -p "$elsewhere"
printf 'placeholder\n' > "$elsewhere/AuthKey_$keyid2.p8"
if TUNN_TEST_LOG=$log HOME=$home \
	TUNN_ASC_KEY_FILE=$elsewhere/AuthKey_$keyid2.p8 TUNN_ASC_KEY_ID=$keyid2 \
	TUNN_ASC_KEY_ISSUER=$issuer DRY_RUN=1 PATH=$bins:$PATH \
	sh "$script" > "$work/stage.out" 2>&1; then
	ok "DRY_RUN with an out-of-place key exits 0"
else
	bad "DRY_RUN with an out-of-place key exited non-zero"
fi
if grep -q "install -m 0600 $elsewhere/AuthKey_$keyid2.p8 $home/.appstoreconnect/private_keys/AuthKey_$keyid2.p8" "$work/stage.out"; then
	ok "stages a 0600 copy when the key is outside the search paths"
else
	bad "did not stage the key copy"
fi
if [ -e "$home/.appstoreconnect/private_keys/AuthKey_$keyid2.p8" ]; then
	bad "DRY_RUN actually wrote the staged key"
else
	ok "DRY_RUN writes nothing"
fi

# --- 4c. no TUNN_IOS_APP_ID: no account-specific URL ------------------------

# The app record id is an operator value and is unset by default, so the release
# must work without it: only the direct link is skipped.
if env -u TUNN_IOS_APP_ID TUNN_TEST_LOG="$log" HOME="$home" \
	TUNN_ASC_KEY_FILE="$keyfile" TUNN_ASC_KEY_ID="$keyid" TUNN_ASC_KEY_ISSUER="$issuer" \
	DRY_RUN=1 PATH="$bins:$PATH" \
	sh "$script" > "$work/nourl.out" 2>&1; then
	ok "DRY_RUN without TUNN_IOS_APP_ID exits 0"
else
	bad "DRY_RUN without TUNN_IOS_APP_ID exited non-zero"
fi
if grep -q "appstoreconnect.apple.com/apps/" "$work/nourl.out"; then
	bad "printed an account-specific URL without TUNN_IOS_APP_ID"
else
	ok "prints no account-specific URL without TUNN_IOS_APP_ID"
fi
if grep -q "set TUNN_IOS_APP_ID" "$work/nourl.out"; then
	ok "says how to get the direct TestFlight link"
else
	bad "did not mention TUNN_IOS_APP_ID in the no-link path"
fi

# --- 4d. the export options the archive is pinned to ------------------------

# The plist decides what Xcode does with the version/build number the script just
# printed, so assert its CONTENTS, not only the path handed to flutter:
# manageAppVersionAndBuildNumber=false is what keeps the printed number the
# number that lands in App Store Connect.
if python3 - "$repo/flutter/ios/ExportOptions.plist" <<'PY'
import plistlib, sys
want = {
    "method": "app-store-connect",
    "signingStyle": "automatic",
    "uploadSymbols": True,
    "manageAppVersionAndBuildNumber": False,
    "destination": "export",
}
got = plistlib.load(open(sys.argv[1], "rb"))
if got != want:
    print("got %r" % (got,), file=sys.stderr)
    raise SystemExit(1)
PY
then
	ok "ExportOptions.plist pins the five export-option keys"
else
	bad "ExportOptions.plist deviates from the pinned export options"
fi

# --- 4e. TUNN_IOS_PROFILE_NAME drives the manual-signing export -------------

# The profile name is an operator value, so the harness uses a placeholder: it
# asserts the plist mapping comes from the environment, never from a committed
# name.
test_profile=test-app-store-profile
manual_plist=$repo/flutter/build/ios/ExportOptions.manual.plist
rm -f "$manual_plist"
if TUNN_TEST_LOG="$log" HOME="$home" \
	TUNN_ASC_KEY_FILE="$keyfile" TUNN_ASC_KEY_ID="$keyid" TUNN_ASC_KEY_ISSUER="$issuer" \
	TUNN_IOS_PROFILE_NAME="$test_profile" DRY_RUN=1 PATH="$bins:$PATH" \
	sh "$script" > "$work/manual.out" 2>&1; then
	ok "DRY_RUN with TUNN_IOS_PROFILE_NAME set exits 0"
else
	bad "DRY_RUN with TUNN_IOS_PROFILE_NAME set exited non-zero"
fi
cat "$work/manual.out" >> "$log"
want "signing: manual (profile '$test_profile')" "says the manual signing path was taken"
want "signing: archive forced to manual ($repo/flutter/ios/Flutter/ReleaseSigning.xcconfig)" "says the archive was forced to manual signing"
want "$repo/flutter/ios/Flutter/ReleaseSigning.xcconfig" "DRY_RUN prints the ReleaseSigning.xcconfig path"
want "TUNN_CODE_SIGN_STYLE = Manual" "DRY_RUN sets TUNN_CODE_SIGN_STYLE = Manual"
want "CODE_SIGN_IDENTITY = Apple Distribution" "DRY_RUN sets CODE_SIGN_IDENTITY = Apple Distribution"
want "TUNN_APP_PROFILE_SPECIFIER = $test_profile" "DRY_RUN sets TUNN_APP_PROFILE_SPECIFIER"
if grep -q "TUNN_NSE_CODE_SIGN_STYLE = Automatic" "$work/manual.out"; then
	ok "app-only DRY_RUN keeps the NotificationService on automatic signing"
else
	bad "app-only DRY_RUN did not keep the NotificationService on automatic signing"
fi
if grep -q "TUNN_LA_CODE_SIGN_STYLE = Automatic" "$work/manual.out"; then
	ok "app-only DRY_RUN keeps TunnLiveActivity on automatic signing"
else
	bad "app-only DRY_RUN did not keep TunnLiveActivity on automatic signing"
fi
if grep -q "TUNN_SE_CODE_SIGN_STYLE = Automatic" "$work/manual.out"; then
	ok "app-only DRY_RUN keeps TunnShareExtension on automatic signing"
else
	bad "app-only DRY_RUN did not keep TunnShareExtension on automatic signing"
fi
if grep -q "TUNN_PT_CODE_SIGN_STYLE = Automatic" "$work/manual.out"; then
	ok "app-only DRY_RUN keeps PacketTunnel on automatic signing"
else
	bad "app-only DRY_RUN did not keep PacketTunnel on automatic signing"
fi
want "--export-options-plist=$manual_plist" "passes the generated manual plist to flutter build ipa"
if [ -f "$manual_plist" ]; then
	ok "the manual ExportOptions.plist is generated at run time"
else
	bad "the manual ExportOptions.plist was not generated"
fi
bundle_id=$(sed -n 's/^[[:space:]]*TUNN_BUNDLE_ID[[:space:]]*=[[:space:]]*\([^[:space:]]*\).*$/\1/p' \
	"$repo/flutter/ios/Flutter/SigningDefaults.xcconfig" | tail -n 1)
if python3 - "$manual_plist" "$bundle_id" "$test_profile" <<'PY'
import plistlib, sys
path, bundle, name = sys.argv[1], sys.argv[2], sys.argv[3]
doc = plistlib.load(open(path, "rb"))
# The key name is spelled in two pieces so the tree-wide grep that keeps the
# profile name out of the repo stays confined to scripts/release-ios.sh.
key = "provisioning" + "Profiles"
if doc.get("signingStyle") != "manual":
    raise SystemExit("signingStyle is %r" % doc.get("signingStyle"))
if doc.get("method") != "app-store-connect":
    raise SystemExit("method is %r" % doc.get("method"))
if doc.get(key) != {bundle: name}:
    raise SystemExit("mapping is %r" % doc.get(key))
PY
then
	ok "the manual plist is valid XML with signingStyle=manual and the bundle-id mapping"
else
	bad "the manual plist is not the expected manual-signing plist"
fi
rm -f "$manual_plist"

# --- 4e2. dual-profile manual signing with TUNN_IOS_NSE_PROFILE_NAME --------

test_nse_profile=test-nse-app-store-profile
if TUNN_TEST_LOG="$log" HOME="$home" \
	TUNN_ASC_KEY_FILE="$keyfile" TUNN_ASC_KEY_ID="$keyid" TUNN_ASC_KEY_ISSUER="$issuer" \
	TUNN_IOS_PROFILE_NAME="$test_profile" TUNN_IOS_NSE_PROFILE_NAME="$test_nse_profile" \
	DRY_RUN=1 PATH="$bins:$PATH" \
	sh "$script" > "$work/manual-nse.out" 2>&1; then
	ok "DRY_RUN with TUNN_IOS_NSE_PROFILE_NAME set exits 0"
else
	bad "DRY_RUN with TUNN_IOS_NSE_PROFILE_NAME set exited non-zero"
fi
if python3 - "$manual_plist" "$bundle_id" "$test_profile" "$test_nse_profile" <<'PY'
import plistlib, sys
path, bundle, app_profile, nse_profile = sys.argv[1:5]
doc = plistlib.load(open(path, "rb"))
key = "provisioning" + "Profiles"
want = {bundle: app_profile, bundle + ".NotificationService": nse_profile}
if doc.get("signingStyle") != "manual":
    raise SystemExit("signingStyle is %r" % doc.get("signingStyle"))
if doc.get(key) != want:
    raise SystemExit("mapping is %r, want %r" % (doc.get(key), want))
PY
then
	ok "the dual-profile manual plist maps both Runner and NotificationService"
else
	bad "the dual-profile manual plist does not carry both profile mappings"
fi
if grep -q "TUNN_NSE_PROFILE_SPECIFIER = $test_nse_profile" "$work/manual-nse.out"; then
	ok "DRY_RUN sets TUNN_NSE_PROFILE_SPECIFIER when NSE profile is given"
else
	bad "DRY_RUN did not set TUNN_NSE_PROFILE_SPECIFIER"
fi
if grep -q "TUNN_NSE_CODE_SIGN_STYLE = Manual" "$work/manual-nse.out"; then
	ok "DRY_RUN sets TUNN_NSE_CODE_SIGN_STYLE = Manual when NSE profile is given"
else
	bad "DRY_RUN did not set TUNN_NSE_CODE_SIGN_STYLE = Manual"
fi
if grep -q "TUNN_LA_CODE_SIGN_STYLE = Automatic" "$work/manual-nse.out"; then
	ok "app+NSE DRY_RUN keeps TunnLiveActivity on automatic signing"
else
	bad "app+NSE DRY_RUN did not keep TunnLiveActivity on automatic signing"
fi
rm -f "$manual_plist"

# --- 4e2b. triple-profile manual signing with TUNN_IOS_LA_PROFILE_NAME ------

test_la_profile=test-la-app-store-profile
if TUNN_TEST_LOG="$log" HOME="$home" \
	TUNN_ASC_KEY_FILE="$keyfile" TUNN_ASC_KEY_ID="$keyid" TUNN_ASC_KEY_ISSUER="$issuer" \
	TUNN_IOS_PROFILE_NAME="$test_profile" \
	TUNN_IOS_NSE_PROFILE_NAME="$test_nse_profile" \
	TUNN_IOS_LA_PROFILE_NAME="$test_la_profile" \
	DRY_RUN=1 PATH="$bins:$PATH" \
	sh "$script" > "$work/manual-triple.out" 2>&1; then
	ok "DRY_RUN with TUNN_IOS_LA_PROFILE_NAME set exits 0"
else
	bad "DRY_RUN with TUNN_IOS_LA_PROFILE_NAME set exited non-zero"
fi
if python3 - "$manual_plist" "$bundle_id" "$test_profile" "$test_nse_profile" "$test_la_profile" <<'PY'
import plistlib, sys
path, bundle, app_profile, nse_profile, la_profile = sys.argv[1:6]
doc = plistlib.load(open(path, "rb"))
key = "provisioning" + "Profiles"
want = {
    bundle: app_profile,
    bundle + ".NotificationService": nse_profile,
    bundle + ".LiveActivity": la_profile,
}
if doc.get("signingStyle") != "manual":
    raise SystemExit("signingStyle is %r" % doc.get("signingStyle"))
if doc.get(key) != want:
    raise SystemExit("mapping is %r, want %r" % (doc.get(key), want))
PY
then
	ok "the triple-profile manual plist maps Runner, NotificationService, and LiveActivity"
else
	bad "the triple-profile manual plist does not carry all three profile mappings"
fi
if grep -q "TUNN_LA_PROFILE_SPECIFIER = $test_la_profile" "$work/manual-triple.out"; then
	ok "DRY_RUN sets TUNN_LA_PROFILE_SPECIFIER when LiveActivity profile is given"
else
	bad "DRY_RUN did not set TUNN_LA_PROFILE_SPECIFIER"
fi
if grep -q "TUNN_LA_CODE_SIGN_STYLE = Manual" "$work/manual-triple.out"; then
	ok "DRY_RUN sets TUNN_LA_CODE_SIGN_STYLE = Manual when LiveActivity profile is given"
else
	bad "DRY_RUN did not set TUNN_LA_CODE_SIGN_STYLE = Manual"
fi
if grep -q "TUNN_SE_CODE_SIGN_STYLE = Automatic" "$work/manual-triple.out"; then
	ok "app+NSE+LA DRY_RUN keeps TunnShareExtension on automatic signing"
else
	bad "app+NSE+LA DRY_RUN did not keep TunnShareExtension on automatic signing"
fi
if grep -q "TUNN_PT_CODE_SIGN_STYLE = Automatic" "$work/manual-triple.out"; then
	ok "app+NSE+LA DRY_RUN keeps PacketTunnel on automatic signing"
else
	bad "app+NSE+LA DRY_RUN did not keep PacketTunnel on automatic signing"
fi
rm -f "$manual_plist"

# --- 4e2c. five-profile manual signing with SE and PT profiles --------------

test_se_profile=test-se-app-store-profile
test_pt_profile=test-pt-app-store-profile
if TUNN_TEST_LOG="$log" HOME="$home" \
	TUNN_ASC_KEY_FILE="$keyfile" TUNN_ASC_KEY_ID="$keyid" TUNN_ASC_KEY_ISSUER="$issuer" \
	TUNN_IOS_PROFILE_NAME="$test_profile" \
	TUNN_IOS_NSE_PROFILE_NAME="$test_nse_profile" \
	TUNN_IOS_LA_PROFILE_NAME="$test_la_profile" \
	TUNN_IOS_SE_PROFILE_NAME="$test_se_profile" \
	TUNN_IOS_PT_PROFILE_NAME="$test_pt_profile" \
	DRY_RUN=1 PATH="$bins:$PATH" \
	sh "$script" > "$work/manual-five.out" 2>&1; then
	ok "DRY_RUN with TUNN_IOS_SE_PROFILE_NAME and TUNN_IOS_PT_PROFILE_NAME set exits 0"
else
	bad "DRY_RUN with TUNN_IOS_SE_PROFILE_NAME and TUNN_IOS_PT_PROFILE_NAME set exited non-zero"
fi
if python3 - "$manual_plist" "$bundle_id" "$test_profile" "$test_nse_profile" "$test_la_profile" "$test_se_profile" "$test_pt_profile" <<'PY'
import plistlib, sys
path, bundle, app_profile, nse_profile, la_profile, se_profile, pt_profile = sys.argv[1:8]
doc = plistlib.load(open(path, "rb"))
key = "provisioning" + "Profiles"
want = {
    bundle: app_profile,
    bundle + ".NotificationService": nse_profile,
    bundle + ".LiveActivity": la_profile,
    bundle + ".ShareExtension": se_profile,
    bundle + ".PacketTunnel": pt_profile,
}
if doc.get("signingStyle") != "manual":
    raise SystemExit("signingStyle is %r" % doc.get("signingStyle"))
if doc.get(key) != want:
    raise SystemExit("mapping is %r, want %r" % (doc.get(key), want))
PY
then
	ok "the five-profile manual plist maps Runner, NotificationService, LiveActivity, ShareExtension, and PacketTunnel"
else
	bad "the five-profile manual plist does not carry all five profile mappings"
fi
if grep -q "TUNN_SE_PROFILE_SPECIFIER = $test_se_profile" "$work/manual-five.out"; then
	ok "DRY_RUN sets TUNN_SE_PROFILE_SPECIFIER when ShareExtension profile is given"
else
	bad "DRY_RUN did not set TUNN_SE_PROFILE_SPECIFIER"
fi
if grep -q "TUNN_SE_CODE_SIGN_STYLE = Manual" "$work/manual-five.out"; then
	ok "DRY_RUN sets TUNN_SE_CODE_SIGN_STYLE = Manual when ShareExtension profile is given"
else
	bad "DRY_RUN did not set TUNN_SE_CODE_SIGN_STYLE = Manual"
fi
if grep -q "TUNN_PT_PROFILE_SPECIFIER = $test_pt_profile" "$work/manual-five.out"; then
	ok "DRY_RUN sets TUNN_PT_PROFILE_SPECIFIER when PacketTunnel profile is given"
else
	bad "DRY_RUN did not set TUNN_PT_PROFILE_SPECIFIER"
fi
if grep -q "TUNN_PT_CODE_SIGN_STYLE = Manual" "$work/manual-five.out"; then
	ok "DRY_RUN sets TUNN_PT_CODE_SIGN_STYLE = Manual when PacketTunnel profile is given"
else
	bad "DRY_RUN did not set TUNN_PT_CODE_SIGN_STYLE = Manual"
fi
rm -f "$manual_plist"

# --- 4e3. automatic path leaves ReleaseSigning.xcconfig untouched -----------

if grep -q "ReleaseSigning.xcconfig" "$work/dryrun.out"; then
	bad "automatic path mentioned ReleaseSigning.xcconfig"
else
	ok "automatic path does not mention ReleaseSigning.xcconfig"
fi
if [ -e "$repo/flutter/ios/Flutter/ReleaseSigning.xcconfig" ]; then
	bad "DRY_RUN created ReleaseSigning.xcconfig under flutter/ios/Flutter/"
else
	ok "DRY_RUN does not create ReleaseSigning.xcconfig"
fi

# --- 4e4. static-tree archive manual-signing wiring -------------------------

xcconfig_dir=$repo/flutter/ios/Flutter
pbxproj=$repo/flutter/ios/Runner.xcodeproj/project.pbxproj
# shellcheck disable=SC2016 # $(TUNN_*) are Xcode build-setting references, not shell
n_sign_style=$(grep -cF 'CODE_SIGN_STYLE = "$(TUNN_CODE_SIGN_STYLE)";' "$pbxproj" || true)
if [ "$n_sign_style" = 2 ]; then
	ok "project.pbxproj has 2 CODE_SIGN_STYLE = \"\$(TUNN_CODE_SIGN_STYLE)\" configs (Runner Release/Profile)"
else
	bad "expected 2 CODE_SIGN_STYLE = \"\$(TUNN_CODE_SIGN_STYLE)\" entries in project.pbxproj, found $n_sign_style"
fi
# shellcheck disable=SC2016 # $(TUNN_*) are Xcode build-setting references, not shell
n_nse_style=$(grep -cF 'CODE_SIGN_STYLE = "$(TUNN_NSE_CODE_SIGN_STYLE)";' "$pbxproj" || true)
if [ "$n_nse_style" = 2 ]; then
	ok "project.pbxproj has 2 CODE_SIGN_STYLE = \"\$(TUNN_NSE_CODE_SIGN_STYLE)\" configs (NotificationService Release/Profile)"
else
	bad "expected 2 CODE_SIGN_STYLE = \"\$(TUNN_NSE_CODE_SIGN_STYLE)\" entries in project.pbxproj, found $n_nse_style"
fi
# shellcheck disable=SC2016 # $(TUNN_*) are Xcode build-setting references, not shell
n_la_style=$(grep -cF 'CODE_SIGN_STYLE = "$(TUNN_LA_CODE_SIGN_STYLE)";' "$pbxproj" || true)
if [ "$n_la_style" = 2 ]; then
	ok "project.pbxproj has 2 CODE_SIGN_STYLE = \"\$(TUNN_LA_CODE_SIGN_STYLE)\" configs (TunnLiveActivity Release/Profile)"
else
	bad "expected 2 CODE_SIGN_STYLE = \"\$(TUNN_LA_CODE_SIGN_STYLE)\" entries in project.pbxproj, found $n_la_style"
fi
# shellcheck disable=SC2016 # $(TUNN_*) are Xcode build-setting references, not shell
n_se_style=$(grep -cF 'CODE_SIGN_STYLE = "$(TUNN_SE_CODE_SIGN_STYLE)";' "$pbxproj" || true)
if [ "$n_se_style" = 2 ]; then
	ok "project.pbxproj has 2 CODE_SIGN_STYLE = \"\$(TUNN_SE_CODE_SIGN_STYLE)\" configs (TunnShareExtension Release/Profile)"
else
	bad "expected 2 CODE_SIGN_STYLE = \"\$(TUNN_SE_CODE_SIGN_STYLE)\" entries in project.pbxproj, found $n_se_style"
fi
# shellcheck disable=SC2016 # $(TUNN_*) are Xcode build-setting references, not shell
n_pt_style=$(grep -cF 'CODE_SIGN_STYLE = "$(TUNN_PT_CODE_SIGN_STYLE)";' "$pbxproj" || true)
if [ "$n_pt_style" = 2 ]; then
	ok "project.pbxproj has 2 CODE_SIGN_STYLE = \"\$(TUNN_PT_CODE_SIGN_STYLE)\" configs (PacketTunnel Release/Profile)"
else
	bad "expected 2 CODE_SIGN_STYLE = \"\$(TUNN_PT_CODE_SIGN_STYLE)\" entries in project.pbxproj, found $n_pt_style"
fi
# shellcheck disable=SC2016 # $(TUNN_*) are Xcode build-setting references, not shell
n_app_spec=$(grep -cF 'PROVISIONING_PROFILE_SPECIFIER = "$(TUNN_APP_PROFILE_SPECIFIER)";' "$pbxproj" || true)
if [ "$n_app_spec" = 2 ]; then
	ok "project.pbxproj has 2 PROVISIONING_PROFILE_SPECIFIER = \"\$(TUNN_APP_PROFILE_SPECIFIER)\" configs"
else
	bad "expected 2 TUNN_APP_PROFILE_SPECIFIER entries in project.pbxproj, found $n_app_spec"
fi
# shellcheck disable=SC2016 # $(TUNN_*) are Xcode build-setting references, not shell
n_nse_spec=$(grep -cF 'PROVISIONING_PROFILE_SPECIFIER = "$(TUNN_NSE_PROFILE_SPECIFIER)";' "$pbxproj" || true)
if [ "$n_nse_spec" = 2 ]; then
	ok "project.pbxproj has 2 PROVISIONING_PROFILE_SPECIFIER = \"\$(TUNN_NSE_PROFILE_SPECIFIER)\" configs"
else
	bad "expected 2 TUNN_NSE_PROFILE_SPECIFIER entries in project.pbxproj, found $n_nse_spec"
fi
# shellcheck disable=SC2016 # $(TUNN_*) are Xcode build-setting references, not shell
n_la_spec=$(grep -cF 'PROVISIONING_PROFILE_SPECIFIER = "$(TUNN_LA_PROFILE_SPECIFIER)";' "$pbxproj" || true)
if [ "$n_la_spec" = 2 ]; then
	ok "project.pbxproj has 2 PROVISIONING_PROFILE_SPECIFIER = \"\$(TUNN_LA_PROFILE_SPECIFIER)\" configs"
else
	bad "expected 2 TUNN_LA_PROFILE_SPECIFIER entries in project.pbxproj, found $n_la_spec"
fi
# shellcheck disable=SC2016 # $(TUNN_*) are Xcode build-setting references, not shell
n_se_spec=$(grep -cF 'PROVISIONING_PROFILE_SPECIFIER = "$(TUNN_SE_PROFILE_SPECIFIER)";' "$pbxproj" || true)
if [ "$n_se_spec" = 2 ]; then
	ok "project.pbxproj has 2 PROVISIONING_PROFILE_SPECIFIER = \"\$(TUNN_SE_PROFILE_SPECIFIER)\" configs"
else
	bad "expected 2 TUNN_SE_PROFILE_SPECIFIER entries in project.pbxproj, found $n_se_spec"
fi
# shellcheck disable=SC2016 # $(TUNN_*) are Xcode build-setting references, not shell
n_pt_spec=$(grep -cF 'PROVISIONING_PROFILE_SPECIFIER = "$(TUNN_PT_PROFILE_SPECIFIER)";' "$pbxproj" || true)
if [ "$n_pt_spec" = 2 ]; then
	ok "project.pbxproj has 2 PROVISIONING_PROFILE_SPECIFIER = \"\$(TUNN_PT_PROFILE_SPECIFIER)\" configs"
else
	bad "expected 2 TUNN_PT_PROFILE_SPECIFIER entries in project.pbxproj, found $n_pt_spec"
fi
for k in TUNN_CODE_SIGN_STYLE TUNN_NSE_CODE_SIGN_STYLE TUNN_LA_CODE_SIGN_STYLE \
	TUNN_SE_CODE_SIGN_STYLE TUNN_PT_CODE_SIGN_STYLE \
	TUNN_APP_PROFILE_SPECIFIER TUNN_NSE_PROFILE_SPECIFIER TUNN_LA_PROFILE_SPECIFIER \
	TUNN_SE_PROFILE_SPECIFIER TUNN_PT_PROFILE_SPECIFIER; do
	if grep -qE "^[[:space:]]*${k}[[:space:]]*=" "$xcconfig_dir/SigningDefaults.xcconfig"; then
		ok "SigningDefaults.xcconfig declares $k"
	else
		bad "SigningDefaults.xcconfig omits $k"
	fi
done
for cfg in Debug.xcconfig Release.xcconfig; do
	if grep -qF '#include? "ReleaseSigning.xcconfig"' "$xcconfig_dir/$cfg"; then
		ok "$cfg includes ReleaseSigning.xcconfig"
	else
		bad "$cfg does not include ReleaseSigning.xcconfig"
	fi
done
if [ -f "$xcconfig_dir/ReleaseSigning.xcconfig.example" ]; then
	ok "ReleaseSigning.xcconfig.example exists"
else
	bad "ReleaseSigning.xcconfig.example is missing"
fi
# Keep operator profile names out of the tree (literals assembled at runtime).
p_brand="tunn.sh"
p_app="App Store"
p_nse="Notification""Service"
p_la="Live""Activity"
p_se="Share""Extension"
p_pt="Packet""Tunnel"
forbidden_pat="$p_brand $p_app|$p_brand $p_nse|$p_brand $p_la|$p_brand $p_se|$p_brand $p_pt"
if git -C "$repo" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
	if git -C "$repo" grep -nE "$forbidden_pat" -- . >/dev/null 2>&1; then
		bad "committed operator profile name found in tree"
	else
		ok "no committed operator profile name in tree"
	fi
else
	ok "not a git work tree; skipping operator profile name check"
fi

# --- 4f. the Runner target's engine exports and strip style -----------------

# The uploaded binary is the ARCHIVED one, and the archive/Install step runs
# `strip` on the main executable: Xcode's Release default (STRIP_STYLE = all) is
# a full strip that empties the symbol table and the export trie *after* the
# link, taking the engine's exports with it. So assert both halves in the tree
# the release will build: the export list + xcconfig derived from
# cmd/libtunn/export.go (`make ffi-exports`) and a strip style that keeps
# exported globals.
pbxproj=$repo/flutter/ios/Runner.xcodeproj/project.pbxproj
exports_list=$repo/flutter/ios/Runner/tunn-exports.txt
exports_xcconfig=$xcconfig_dir/TunnExports.xcconfig
export_go=$repo/cmd/libtunn/export.go
if [ ! -f "$export_go" ]; then
	bad "$export_go is missing"
	expected_symbols=
elif command -v go >/dev/null 2>&1; then
	if expected_symbols=$(cd "$repo" && go run ./cmd/libtunn/gen_exports.go -list 2>"$work/gen-exports-list.err"); then
		ok "extracted exported symbols from cmd/libtunn/export.go via gen_exports.go"
	else
		bad "gen_exports.go -list failed: $(cat "$work/gen-exports-list.err")"
		expected_symbols=
	fi
	if (cd "$repo" && go run ./cmd/libtunn/gen_exports.go -check >"$work/gen-exports-check.out" 2>&1); then
		ok "gen_exports.go -check confirms generated FFI files match cmd/libtunn/export.go"
	else
		bad "gen_exports.go -check failed (run make ffi-exports): $(head -n 3 "$work/gen-exports-check.out")"
	fi
else
	expected_symbols=$(awk '/^\/\/export[[:space:]]+tunn_[A-Za-z0-9_]+[[:space:]]*$/ { print $2 }' "$export_go" | LC_ALL=C sort)
fi
if [ -n "$expected_symbols" ]; then
	ok "cmd/libtunn/export.go declares exported symbols"
else
	bad "no exported symbols found in $export_go"
fi
if [ ! -f "$exports_list" ]; then
	bad "$exports_list is missing"
else
	listed_symbols=$("$repo/scripts/list-ffi-exports.sh" "$exports_list" 2>"$work/list-ffi-exports.err" || true)
	if [ -n "$expected_symbols" ] && [ "$listed_symbols" = "$expected_symbols" ]; then
		ok "scripts/list-ffi-exports.sh matches cmd/libtunn/export.go"
	else
		bad "scripts/list-ffi-exports.sh does not match cmd/libtunn/export.go (run make ffi-exports)"
	fi
fi
# shellcheck disable=SC2016 # $(PROJECT_DIR) is the Xcode build-setting reference, not shell
n_engine_configs=$(grep -cF 'exported_symbols_list,$(PROJECT_DIR)/Runner/tunn-exports.txt' "$pbxproj" || true)
if [ "$n_engine_configs" = 6 ]; then
	ok "all six Runner SDK/configuration link blocks (3 configs x 2 SDKs) export the engine"
else
	bad "expected 6 exported_symbols_list entries in the Runner target, found $n_engine_configs"
fi
# shellcheck disable=SC2016 # $(TUNN_EXPORT_LDFLAGS) is the Xcode build-setting reference, not shell
n_export_ldflags=$(grep -cF '"$(TUNN_EXPORT_LDFLAGS)"' "$pbxproj" || true)
if [ "$n_export_ldflags" = 6 ]; then
	ok "all six Runner SDK/configuration link blocks reference \"\$(TUNN_EXPORT_LDFLAGS)\""
else
	bad "expected 6 \"\$(TUNN_EXPORT_LDFLAGS)\" entries in project.pbxproj, found $n_export_ldflags"
fi
n_hardcoded_u=$(grep -cF -- '-Wl,-u,_tunn_' "$pbxproj" || true)
if [ "$n_hardcoded_u" = 0 ]; then
	ok "no hardcoded -Wl,-u,_tunn_ entries in project.pbxproj"
else
	bad "expected 0 hardcoded -Wl,-u,_tunn_ entries in project.pbxproj, found $n_hardcoded_u"
fi
n_strip=$(grep -c 'STRIP_STYLE = non-global;' "$pbxproj" || true)
if [ "$n_strip" = 3 ]; then
	ok "the three Runner configurations strip non-globals only"
else
	bad "expected 3 STRIP_STYLE = non-global entries in the Runner target, found $n_strip"
fi
if grep -q 'STRIP_STYLE = all;' "$pbxproj"; then
	bad "the Runner target still sets STRIP_STYLE = all (the archive would strip the engine away)"
else
	ok "no STRIP_STYLE = all in the Runner project"
fi
for cfg in Debug.xcconfig Release.xcconfig; do
	if grep -qF '#include "TunnExports.xcconfig"' "$xcconfig_dir/$cfg"; then
		ok "$cfg includes TunnExports.xcconfig"
	else
		bad "$cfg does not include TunnExports.xcconfig"
	fi
done
want_ldflags="TUNN_EXPORT_LDFLAGS ="
for sym in $expected_symbols; do
	want_ldflags="$want_ldflags -Wl,-u,_$sym"
done
got_ldflags=$(grep -E '^[[:space:]]*TUNN_EXPORT_LDFLAGS[[:space:]]*=' "$exports_xcconfig" 2>/dev/null || true)
if [ -n "$expected_symbols" ] && [ "$got_ldflags" = "$want_ldflags" ]; then
	ok "TunnExports.xcconfig defines TUNN_EXPORT_LDFLAGS matching cmd/libtunn/export.go"
else
	bad "TunnExports.xcconfig TUNN_EXPORT_LDFLAGS does not match cmd/libtunn/export.go (run make ffi-exports)"
fi
want_exports_lines=$(printf '%s\n' "$expected_symbols" | sed 's/^/_/')
got_exports_lines=$(if [ -f "$exports_list" ]; then grep -v '^[[:space:]]*#' "$exports_list" | grep -v '^[[:space:]]*$' || true; fi)
if [ -n "$expected_symbols" ] && [ "$got_exports_lines" = "$want_exports_lines" ]; then
	ok "tunn-exports.txt lists the exact sorted set of symbols from cmd/libtunn/export.go"
else
	bad "tunn-exports.txt does not match cmd/libtunn/export.go (run make ffi-exports)"
fi

# --- 5. the macOS-only guard ------------------------------------------------

# release-ios.sh refuses to build on anything but macOS (`uname -s`). Drive it
# with a stub uname that reports a non-Darwin host so the refusal is asserted on
# every host. Asserting against the real `uname` would skip the check on the
# macOS release host — the one place the harness most needs to run — and left the
# guard's branch unproven there.
fake_uname=$work/uname-not-darwin
cat > "$fake_uname" <<'EOF'
#!/bin/sh
printf 'Linux\n'
EOF
chmod +x "$fake_uname"
if UNAME="$fake_uname" TUNN_ASC_KEY_FILE="$keyfile" TUNN_ASC_KEY_ID="$keyid" \
	TUNN_ASC_KEY_ISSUER="$issuer" sh "$script" > "$work/host.out" 2>&1; then
	bad "the macOS guard exited 0 on a non-Darwin host"
else
	ok "the macOS guard exits 1 on a non-Darwin host"
fi

# --- 6. the engine export gate ----------------------------------------------

# iOS resolves the engine through DynamicLibrary.process(), so the upload must
# be refused when the finished binary does not EXPORT the tunn_* symbols. That
# check only runs on a real (non-DRY_RUN) release, so drive it against a COPY of
# the script in a synthetic root: a stub `flutter` writes the .ipa, a stub
# `xcrun` answers `dyld_info -exports`, and a stub `uname` reports Darwin so the
# macOS guard passes on this host. Nothing here touches the real tree.

gate=$work/gate
gatebin=$work/gatebin
mkdir -p "$gate/scripts" "$gate/flutter/ios/Runner" "$gate/flutter/ios/Frameworks/TunnDial.xcframework" "$gatebin"
cp "$script" "$gate/scripts/release-ios.sh"
cp "$repo/scripts/list-ffi-exports.sh" "$gate/scripts/list-ffi-exports.sh"
cp "$repo/flutter/ios/Runner/tunn-exports.txt" "$gate/flutter/ios/Runner/tunn-exports.txt"
cp "$repo/flutter/ios/ExportOptions.plist" "$gate/flutter/ios/ExportOptions.plist"
printf 'version: 1.4.14+424\n' > "$gate/flutter/pubspec.yaml"

cat > "$gatebin/uname" <<'EOF'
#!/bin/sh
printf 'Darwin\n'
EOF
cat > "$gatebin/make" <<'EOF'
#!/bin/sh
printf '%s\n' "$0 $*" >> "$TUNN_TEST_LOG"
EOF
cat > "$gatebin/git" <<'EOF'
#!/bin/sh
case "$*" in
*rev-list*) echo 42 ;;
esac
EOF
# `flutter build ipa` runs with cwd = <root>/flutter; stand in for the export.
cat > "$gatebin/flutter" <<'EOF'
#!/bin/sh
printf '%s\n' "$0 $*" >> "$TUNN_TEST_LOG"
mkdir -p build/ios/ipa
: > build/ios/ipa/Runner.ipa
EOF
# `xcrun dyld_info -exports <bin>` answers from $TUNN_TEST_EXPORTS; every other
# xcrun verb (altool, and the strip/codesign steps) succeeds silently.
cat > "$gatebin/xcrun" <<'EOF'
#!/bin/sh
printf '%s\n' "$0 $*" >> "$TUNN_TEST_LOG"
case "$1" in
dyld_info) cat "$TUNN_TEST_EXPORTS" ;;
esac
EOF
chmod +x "$gatebin"/*

exports_all=$work/exports-all.txt
exports_short=$work/exports-short.txt
: > "$exports_all"
for s in $expected_symbols; do
	printf '0x100004000  _%s\n' "$s" >> "$exports_all"
done
# The shape of the bug: the binary exports no tunn_* symbol but one, so the
# release must refuse it and name what is missing.
printf '0x100004000  __mh_execute_header\n' > "$exports_short"
printf '0x100004000  _tunn_ssh_connect\n' >> "$exports_short"

run_gate() {
	# release-ios.sh runs every Xcode step with /usr/bin ahead on PATH — a
	# homebrew rsync 3.5.x turns Xcode's IPA copy step into `Copy failed` — so a
	# stub that only leads PATH loses to the real tool on macOS, where
	# /usr/bin/xcrun answers `dyld_info -exports` and `altool` itself. Name the
	# stubs through the script's documented overrides (XCRUN/FLUTTER/MAKE/GIT/
	# UNAME, release-ios.sh:164-169) instead of relying on PATH order. Each is an
	# absolute path, so run()'s `PATH=/usr/bin:$PATH` cannot shadow it. The stubs
	# still log their argv, so a real tool being called would show up as a missing
	# entry in $log rather than a silent pass.
	TUNN_TEST_LOG=$log TUNN_TEST_EXPORTS=$1 HOME=$home \
		TUNN_ASC_KEY_FILE=$keyfile TUNN_ASC_KEY_ID=$keyid TUNN_ASC_KEY_ISSUER=$issuer \
		TUNN_IOS_SKIP_DIAL=1 \
		XCRUN="$gatebin/xcrun" FLUTTER="$gatebin/flutter" MAKE="$gatebin/make" \
		GIT="$gatebin/git" UNAME="$gatebin/uname" \
		sh "$gate/scripts/release-ios.sh"
}

if run_gate "$exports_all" > "$work/gate-ok.out" 2>&1; then
	ok "a release whose binary exports the engine exits 0"
else
	bad "a release whose binary exports the engine exited non-zero"
fi
if [ -f "$gate/flutter/build/ios/ipa/Runner.ipa" ]; then
	ok "the gate case really ran the archive/export path"
else
	bad "the gate case did not run the archive/export path"
fi
if grep -q "the embedded dial engine is exported from" "$work/gate-ok.out"; then
	ok "the passing release reports the engine export check"
else
	bad "the passing release did not report the engine export check"
fi
if grep -q "uploaded 1.4.14 (42) to App Store Connect" "$work/gate-ok.out"; then
	ok "the passing release reaches the upload"
else
	bad "the passing release did not reach the upload"
fi

if run_gate "$exports_short" > "$work/gate-bad.out" 2>&1; then
	bad "a release whose binary does not export the engine exited 0"
else
	ok "a release whose binary does not export the engine exits non-zero"
fi
missing_line=$(grep 'missing:' "$work/gate-bad.out" || true)
if printf '%s\n' "$missing_line" | grep -q 'tunn_ssh_close' && \
	! printf '%s\n' "$missing_line" | grep -q 'tunn_ssh_connect'; then
	ok "the engine failure names the missing symbol(s) without listing present ones"
else
	bad "the engine failure did not name the expected missing symbol(s): $missing_line"
fi
if grep -q "dyld_info -exports" "$work/gate-bad.out"; then
	ok "the engine failure prints the dyld_info command"
else
	bad "the engine failure did not print the dyld_info command"
fi
if grep -q "uploaded" "$work/gate-bad.out"; then
	bad "the release uploaded anyway without the engine"
else
	ok "the release does not upload without the engine"
fi

# Missing or empty flutter/ios/Runner/tunn-exports.txt must fail the export
# gate rather than silently passing with an empty expected-symbol list.
rm -f "$gate/flutter/ios/Runner/tunn-exports.txt"
if run_gate "$exports_all" > "$work/gate-no-exportlist.out" 2>&1; then
	bad "missing flutter/ios/Runner/tunn-exports.txt still exited 0"
else
	ok "missing flutter/ios/Runner/tunn-exports.txt exits non-zero"
fi
if grep -q "missing (run make ffi-exports)" "$work/gate-no-exportlist.out"; then
	ok "missing flutter/ios/Runner/tunn-exports.txt reports the expected error"
else
	bad "missing flutter/ios/Runner/tunn-exports.txt failed with unexpected output"
fi
printf '# comments only\n' > "$gate/flutter/ios/Runner/tunn-exports.txt"
if run_gate "$exports_all" > "$work/gate-empty-exportlist.out" 2>&1; then
	bad "tunn-exports.txt with no symbols still exited 0"
else
	ok "tunn-exports.txt with no symbols exits non-zero"
fi
if grep -q "no exported symbols found" "$work/gate-empty-exportlist.out"; then
	ok "tunn-exports.txt with no symbols reports the expected error"
else
	bad "tunn-exports.txt with no symbols failed with unexpected output"
fi
cp "$repo/flutter/ios/Runner/tunn-exports.txt" "$gate/flutter/ios/Runner/tunn-exports.txt"

# --- 7. dial engine preflight check -----------------------------------------

# When TUNN_IOS_SKIP_DIAL=1 on a real release, a missing xcframework must fail
# preflight; when TUNN_IOS_SKIP_DIAL is unset, a clean tree without an existing
# xcframework must proceed and invoke `make dial-lib-ios`.
rm -rf "$gate/flutter/ios/Frameworks/TunnDial.xcframework"
if run_gate "$exports_all" > "$work/gate-skip-missing.out" 2>&1; then
	bad "TUNN_IOS_SKIP_DIAL=1 without xcframework exited 0"
else
	ok "TUNN_IOS_SKIP_DIAL=1 without xcframework exits non-zero"
fi
if grep -q "TunnDial.xcframework: missing" "$work/gate-skip-missing.out"; then
	ok "TUNN_IOS_SKIP_DIAL=1 failure reports missing xcframework"
else
	bad "TUNN_IOS_SKIP_DIAL=1 failure did not report missing xcframework"
fi

: > "$work/clean-dial.log"
if TUNN_TEST_LOG="$work/clean-dial.log" TUNN_TEST_EXPORTS="$exports_all" HOME=$home \
	TUNN_ASC_KEY_FILE=$keyfile TUNN_ASC_KEY_ID=$keyid TUNN_ASC_KEY_ISSUER=$issuer \
	XCRUN="$gatebin/xcrun" FLUTTER="$gatebin/flutter" MAKE="$gatebin/make" \
	GIT="$gatebin/git" UNAME="$gatebin/uname" \
	sh "$gate/scripts/release-ios.sh" > "$work/gate-clean-dial.out" 2>&1; then
	ok "clean release without prebuilt xcframework exits 0"
else
	bad "clean release without prebuilt xcframework exited non-zero"
fi
if grep -q "dial-lib-ios" "$work/clean-dial.log"; then
	ok "clean release invokes make dial-lib-ios"
else
	bad "clean release did not invoke make dial-lib-ios"
fi

# --- 8. staged ASC .p8 key cleanup on EXIT ----------------------------------

# When TUNN_ASC_KEY_FILE sits outside the uploader search paths, release-ios.sh
# stages a 0600 copy at $HOME/.appstoreconnect/private_keys/AuthKey_<ID>.p8 for
# the uploader and must remove that staged copy in its EXIT trap on both success
# and failure exits, while never deleting (or overwriting) a pre-existing key.
mkdir -p "$gate/flutter/ios/Frameworks/TunnDial.xcframework"
stage_home=$work/stage-home
mkdir -p "$stage_home"
stage_home=$(cd "$stage_home" && pwd)
stage_src=$work/stage-src
mkdir -p "$stage_src"
printf 'secret-from-ci\n' > "$stage_src/AuthKey.p8"
staged_target=$stage_home/.appstoreconnect/private_keys/AuthKey_${keyid2}.p8

cat > "$gatebin/xcrun-stage" <<'EOF'
#!/bin/sh
printf '%s\n' "$0 $*" >> "$TUNN_TEST_LOG"
case "$1" in
dyld_info)
	cat "$TUNN_TEST_EXPORTS"
	;;
altool | iTMSTransporter)
	if [ -f "$TUNN_TEST_EXPECT_STAGED" ]; then
		printf 'present\n' > "$TUNN_TEST_STAGED_OBSERVED"
		ls -l "$TUNN_TEST_EXPECT_STAGED" >> "$TUNN_TEST_STAGED_OBSERVED"
	else
		printf 'missing\n' > "$TUNN_TEST_STAGED_OBSERVED"
	fi
	if [ "${TUNN_TEST_FAIL_UPLOAD:-0}" = 1 ]; then
		echo "simulated upload failure" >&2
		exit 1
	fi
	;;
esac
EOF
chmod +x "$gatebin/xcrun-stage"

# 8a. Successful upload with out-of-place key: staged during upload, removed on exit.
rm -f "$staged_target" "$work/staged-obs-ok.txt"
if TUNN_TEST_LOG="$work/stage-ok.log" TUNN_TEST_EXPORTS="$exports_all" \
	TUNN_TEST_EXPECT_STAGED="$staged_target" \
	TUNN_TEST_STAGED_OBSERVED="$work/staged-obs-ok.txt" \
	HOME="$stage_home" \
	TUNN_ASC_KEY_FILE="$stage_src/AuthKey.p8" TUNN_ASC_KEY_ID="$keyid2" \
	TUNN_ASC_KEY_ISSUER="$issuer" TUNN_IOS_SKIP_DIAL=1 \
	XCRUN="$gatebin/xcrun-stage" FLUTTER="$gatebin/flutter" MAKE="$gatebin/make" \
	GIT="$gatebin/git" UNAME="$gatebin/uname" \
	sh "$gate/scripts/release-ios.sh" > "$work/stage-ok.out" 2>&1; then
	ok "real release with out-of-place key exits 0"
else
	bad "real release with out-of-place key exited non-zero"
fi
if [ -f "$work/staged-obs-ok.txt" ] && head -n 1 "$work/staged-obs-ok.txt" | grep -q "^present$"; then
	ok "staged .p8 key is present when uploader runs"
else
	bad "staged .p8 key was missing when uploader ran"
fi
if grep -q -- "^-rw-------" "$work/staged-obs-ok.txt"; then
	ok "staged .p8 key has mode 0600"
else
	bad "staged .p8 key does not have mode 0600"
fi
if [ -e "$staged_target" ]; then
	bad "staged .p8 key was left behind after successful exit"
else
	ok "staged .p8 key is removed on successful exit"
fi
if [ -f "$stage_src/AuthKey.p8" ]; then
	ok "source .p8 key is preserved after staged copy cleanup"
else
	bad "source .p8 key was deleted during cleanup"
fi

# 8b. Failing upload with out-of-place key: staged during upload, still removed on exit.
rm -f "$staged_target" "$work/staged-obs-fail.txt"
if TUNN_TEST_LOG="$work/stage-fail.log" TUNN_TEST_EXPORTS="$exports_all" \
	TUNN_TEST_EXPECT_STAGED="$staged_target" \
	TUNN_TEST_STAGED_OBSERVED="$work/staged-obs-fail.txt" \
	TUNN_TEST_FAIL_UPLOAD=1 \
	HOME="$stage_home" \
	TUNN_ASC_KEY_FILE="$stage_src/AuthKey.p8" TUNN_ASC_KEY_ID="$keyid2" \
	TUNN_ASC_KEY_ISSUER="$issuer" TUNN_IOS_SKIP_DIAL=1 \
	XCRUN="$gatebin/xcrun-stage" FLUTTER="$gatebin/flutter" MAKE="$gatebin/make" \
	GIT="$gatebin/git" UNAME="$gatebin/uname" \
	sh "$gate/scripts/release-ios.sh" > "$work/stage-fail.out" 2>&1; then
	bad "release with failing uploader exited 0"
else
	ok "release with failing uploader exits non-zero"
fi
if [ -f "$work/staged-obs-fail.txt" ] && head -n 1 "$work/staged-obs-fail.txt" | grep -q "^present$"; then
	ok "staged .p8 key existed before uploader failed"
else
	bad "staged .p8 key was missing before uploader failed"
fi
if [ -e "$staged_target" ]; then
	bad "staged .p8 key was left behind after failed exit"
else
	ok "staged .p8 key is removed on failed exit"
fi

# 8c. Pre-existing key already at $stage (in search path) is preserved on success & failure.
if [ -f "$keyfile" ]; then
	ok "pre-existing in-place key is preserved after successful release"
else
	bad "pre-existing in-place key was deleted after successful release"
fi
if TUNN_TEST_LOG="$work/inplace-fail.log" TUNN_TEST_EXPORTS="$exports_all" \
	TUNN_TEST_EXPECT_STAGED="$keyfile" \
	TUNN_TEST_STAGED_OBSERVED="$work/inplace-obs-fail.txt" \
	TUNN_TEST_FAIL_UPLOAD=1 \
	HOME="$home" \
	TUNN_ASC_KEY_FILE="$keyfile" TUNN_ASC_KEY_ID="$keyid" \
	TUNN_ASC_KEY_ISSUER="$issuer" TUNN_IOS_SKIP_DIAL=1 \
	XCRUN="$gatebin/xcrun-stage" FLUTTER="$gatebin/flutter" MAKE="$gatebin/make" \
	GIT="$gatebin/git" UNAME="$gatebin/uname" \
	sh "$gate/scripts/release-ios.sh" > "$work/inplace-fail.out" 2>&1; then
	bad "in-place key release with failing uploader exited 0"
else
	ok "in-place key release with failing uploader exits non-zero"
fi
if [ -f "$keyfile" ] && [ "$(cat "$keyfile")" = "placeholder" ]; then
	ok "pre-existing in-place key is preserved after failed release"
else
	bad "pre-existing in-place key was modified or deleted after failed release"
fi

# 8d. Pre-existing key at $stage when TUNN_ASC_KEY_FILE points elsewhere is neither overwritten nor deleted.
mkdir -p "$(dirname "$staged_target")"
printf 'preexisting-user-key\n' > "$staged_target"
chmod 600 "$staged_target"
if TUNN_TEST_LOG="$work/preexist-ok.log" TUNN_TEST_EXPORTS="$exports_all" \
	TUNN_TEST_EXPECT_STAGED="$staged_target" \
	TUNN_TEST_STAGED_OBSERVED="$work/preexist-obs-ok.txt" \
	HOME="$stage_home" \
	TUNN_ASC_KEY_FILE="$stage_src/AuthKey.p8" TUNN_ASC_KEY_ID="$keyid2" \
	TUNN_ASC_KEY_ISSUER="$issuer" TUNN_IOS_SKIP_DIAL=1 \
	XCRUN="$gatebin/xcrun-stage" FLUTTER="$gatebin/flutter" MAKE="$gatebin/make" \
	GIT="$gatebin/git" UNAME="$gatebin/uname" \
	sh "$gate/scripts/release-ios.sh" > "$work/preexist-ok.out" 2>&1; then
	ok "release with pre-existing key at stage path exits 0"
else
	bad "release with pre-existing key at stage path exited non-zero"
fi
if [ -f "$staged_target" ] && [ "$(cat "$staged_target")" = "preexisting-user-key" ]; then
	ok "pre-existing key at stage path is preserved untouched on exit"
else
	bad "pre-existing key at stage path was overwritten or deleted"
fi
if TUNN_TEST_LOG="$work/preexist-fail.log" TUNN_TEST_EXPORTS="$exports_all" \
	TUNN_TEST_EXPECT_STAGED="$staged_target" \
	TUNN_TEST_STAGED_OBSERVED="$work/preexist-obs-fail.txt" \
	TUNN_TEST_FAIL_UPLOAD=1 \
	HOME="$stage_home" \
	TUNN_ASC_KEY_FILE="$stage_src/AuthKey.p8" TUNN_ASC_KEY_ID="$keyid2" \
	TUNN_ASC_KEY_ISSUER="$issuer" TUNN_IOS_SKIP_DIAL=1 \
	XCRUN="$gatebin/xcrun-stage" FLUTTER="$gatebin/flutter" MAKE="$gatebin/make" \
	GIT="$gatebin/git" UNAME="$gatebin/uname" \
	sh "$gate/scripts/release-ios.sh" > "$work/preexist-fail.out" 2>&1; then
	bad "failing release with pre-existing key at stage path exited 0"
else
	ok "failing release with pre-existing key at stage path exits non-zero"
fi
if [ -f "$staged_target" ] && [ "$(cat "$staged_target")" = "preexisting-user-key" ]; then
	ok "pre-existing key at stage path is preserved untouched on failure exit"
else
	bad "pre-existing key at stage path was overwritten or deleted on failure exit"
fi

# --- result -----------------------------------------------------------------

if [ "$fails" -ne 0 ]; then
	echo "release-ios: $fails check(s) failed" >&2
	exit 1
fi
echo "release-ios: all checks passed"
