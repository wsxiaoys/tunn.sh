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
home=$work/home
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
want "--apiKey $keyid" "upload passes --apiKey"
want "--apiIssuer $issuer" "upload passes --apiIssuer"
want "appstoreconnect.apple.com/apps/$test_app_id/testflight/ios" "prints the TestFlight URL for TUNN_IOS_APP_ID"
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

# --- 5. the macOS-only guard ------------------------------------------------

host=$(uname -s)
if [ "$host" != Darwin ]; then
	if TUNN_ASC_KEY_FILE=$keyfile TUNN_ASC_KEY_ID=$keyid TUNN_ASC_KEY_ISSUER=$issuer \
		sh "$script" > "$work/host.out" 2>&1; then
		bad "the macOS guard exited 0 on $host"
	else
		ok "the macOS guard exits 1 on $host"
	fi
fi

# --- result -----------------------------------------------------------------

if [ "$fails" -ne 0 ]; then
	echo "release-ios: $fails check(s) failed" >&2
	exit 1
fi
echo "release-ios: all checks passed"
