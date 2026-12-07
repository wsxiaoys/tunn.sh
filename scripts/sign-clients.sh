#!/bin/sh
# Sign the macOS client so macOS treats every version as the same app.
#
# Why: the client installs at one stable path and is upgraded in place. The
# linker's ad-hoc signature (identifier "a.out") gives it a code identity
# (cdhash) that changes on every build, so macOS's TCC can read a fresh program
# at the same path as a new app and drop folder access across an upgrade. A
# Developer ID signature gives the client a stable signing identifier
# (sh.tunn.client) and Team ID, so every version is one app.
#
# This is an operator-local release step: the certificate and its private key
# never enter the public tree or CI. With CODESIGN_P12 unset the script is a
# no-op that exits 0, so `make dist` and a from-source build stay green without
# the certificate.
#
# Usage:
#   CODESIGN_P12=/path/tunn-dev-id.p12 \
#   CODESIGN_P12_PASS_FILE=/path/p12.pass \
#     scripts/sign-clients.sh [binary ...]
#
#   scripts/sign-clients.sh --help
#
# The binaries are signed in place (default: dist/tunn-darwin-arm64), and
# dist/SHA256SUMS is refreshed to match.
#
# Environment:
#   CODESIGN_P12            path to a .p12 holding the "Developer ID Application"
#                           certificate and its private key. Required to sign.
#                           When unset the script is a no-op that exits 0.
#   CODESIGN_P12_PASS_FILE  path to a file holding the .p12 password. The
#                           password is only ever handled as a file path, never
#                           read here. (CODESIGN_P12_PASS is accepted as a
#                           legacy alias.)
#   NOTARY_API_KEY_FILE     optional path to an App Store Connect API key JSON
#                           (rcodesign's notary.json: issuer, key id, private
#                           key). When set, the signed binary is wrapped in a
#                           ZIP and submitted for notarization. Notarization is
#                           not required for the SSH-delivered client.
#   RC_SIGN                 path to an rcodesign binary to use. When unset, the
#                           pinned release below is downloaded and
#                           sha256-verified before use.
#   CODESIGN_IDENTIFIER     signing identifier; default sh.tunn.client.
#
set -eu

usage() {
	cat <<'EOF'
Sign the macOS client with a Developer ID Application signature (no Mac needed).

Usage:
  CODESIGN_P12=... CODESIGN_P12_PASS_FILE=... scripts/sign-clients.sh [binary ...]
  scripts/sign-clients.sh --help

With no binary arguments, dist/tunn-darwin-arm64 is signed in place and
dist/SHA256SUMS is refreshed. Signing is ADDITIVE: when CODESIGN_P12 is unset
the script prints a notice and exits 0, so public/CI builds keep succeeding
with the ad-hoc signature.

Environment:
  CODESIGN_P12            .p12 with the "Developer ID Application" cert + key.
                          Required to sign; unset means no-op.
  CODESIGN_P12_PASS_FILE  file holding the .p12 password (never read here).
                          CODESIGN_P12_PASS is accepted as a legacy alias.
  NOTARY_API_KEY_FILE     optional App Store Connect API key JSON; when set the
                          signed binary is zipped and submitted to the notary
                          service and the script waits for the result.
  RC_SIGN                 explicit rcodesign binary to use (default: the pinned,
                          sha256-verified download).
  CODESIGN_IDENTIFIER     signing identifier (default sh.tunn.client).

The signed output keeps a stable identifier (sh.tunn.client) and carries the
hardened-runtime flag, so macOS treats every version as the same app.
EOF
}

case "${1:-}" in
-h | --help)
	usage
	exit 0
	;;
esac

# Pinned rcodesign (indygreg/apple-platform-rs), verified by sha256. Bump the
# version and per-triple sha256 hashes together, deliberately.
RC_VERSION=0.29.0

IDENTIFIER=${CODESIGN_IDENTIFIER:-sh.tunn.client}

# CODESIGN_P12_PASS_FILE is canonical; CODESIGN_P12_PASS is a legacy alias.
P12_PASS_FILE=${CODESIGN_P12_PASS_FILE:-${CODESIGN_P12_PASS:-}}

# The binaries `make dist` writes, in its order — mirrored from the Makefile
# so a refreshed SHA256SUMS keeps the same shape.
DIST_FILES="tunn.sh-linux-amd64 tunn.sh-linux-arm64 tunn.sh-darwin-arm64 tunn-linux-amd64 tunn-linux-arm64 tunn-darwin-arm64 tunn-windows-amd64.exe tunn-windows-arm64.exe"

if [ -z "${CODESIGN_P12:-}" ]; then
	echo "sign-clients: CODESIGN_P12 is not set; leaving the macOS client ad-hoc signed."
	echo "sign-clients: set CODESIGN_P12 (and CODESIGN_P12_PASS_FILE) to sign it."
	exit 0
fi

if [ ! -f "$CODESIGN_P12" ]; then
	echo "sign-clients: CODESIGN_P12=$CODESIGN_P12: not a file" >&2
	exit 1
fi
if [ -z "$P12_PASS_FILE" ]; then
	echo "sign-clients: CODESIGN_P12_PASS_FILE must be the path to a file holding the .p12 password" >&2
	exit 1
fi
if [ ! -f "$P12_PASS_FILE" ]; then
	echo "sign-clients: CODESIGN_P12_PASS_FILE=$P12_PASS_FILE: not a file" >&2
	exit 1
fi

if [ -n "${NOTARY_API_KEY_FILE:-}" ] && [ ! -f "$NOTARY_API_KEY_FILE" ]; then
	echo "sign-clients: NOTARY_API_KEY_FILE=$NOTARY_API_KEY_FILE: not a file" >&2
	exit 1
fi

if [ "$#" -eq 0 ]; then
	set -- dist/tunn-darwin-arm64
fi

# --- rcodesign ---------------------------------------------------------------

if [ -n "${RC_SIGN:-}" ]; then
	rcodesign=$RC_SIGN
else
	RC_SHA256=""
	case "$(uname -s):$(uname -m)" in
	Darwin:arm64)
		RC_TRIPLE=aarch64-apple-darwin
		;;
	Linux:x86_64)
		RC_TRIPLE=x86_64-unknown-linux-musl
		RC_SHA256=dbe85cedd8ee4217b64e9a0e4c2aef92ab8bcaaa41f20bde99781ff02e600002
		;;
	Linux:aarch64 | Linux:arm64)
		RC_TRIPLE=aarch64-unknown-linux-musl
		;;
	*)
		echo "sign-clients: unsupported host $(uname -s)/$(uname -m) for auto-downloading rcodesign; set RC_SIGN to a local rcodesign binary" >&2
		exit 1
		;;
	esac
	if [ -z "$RC_SHA256" ]; then
		echo "sign-clients: no pinned sha256 for rcodesign $RC_VERSION ($RC_TRIPLE); set RC_SIGN to a local rcodesign binary or pin its sha256 in scripts/sign-clients.sh" >&2
		exit 1
	fi
	RC_ASSET=apple-codesign-$RC_VERSION-$RC_TRIPLE.tar.gz
	RC_URL=https://github.com/indygreg/apple-platform-rs/releases/download/apple-codesign/$RC_VERSION/$RC_ASSET

	# Cached once per pinned version; re-verified on every fetch, never trusted
	# from $PATH.
	cache=${XDG_CACHE_HOME:-$HOME/.cache}/tunn.sh
	rcodesign=$cache/apple-codesign-$RC_VERSION-$RC_TRIPLE/rcodesign
	if [ ! -x "$rcodesign" ]; then
		echo "sign-clients: fetching rcodesign $RC_VERSION"
		mkdir -p "$cache"
		tmp=$(mktemp -d "${TMPDIR:-/tmp}/rcodesign.XXXXXX")
		trap 'rm -rf "$tmp"' EXIT
		curl -fsSL -o "$tmp/$RC_ASSET" "$RC_URL"
		if command -v sha256sum >/dev/null 2>&1; then
			got=$(sha256sum "$tmp/$RC_ASSET" | cut -d' ' -f1)
		else
			got=$(shasum -a 256 "$tmp/$RC_ASSET" | cut -d' ' -f1)
		fi
		if [ "$got" != "$RC_SHA256" ]; then
			echo "sign-clients: rcodesign sha256 mismatch" >&2
			echo "  want: $RC_SHA256" >&2
			echo "  got:  $got" >&2
			exit 1
		fi
		tar -xzf "$tmp/$RC_ASSET" -C "$tmp"
		mkdir -p "$(dirname "$rcodesign")"
		cp "$tmp/apple-codesign-$RC_VERSION-$RC_TRIPLE/rcodesign" "$rcodesign"
		chmod 0755 "$rcodesign"
		rm -rf "$tmp"
		trap - EXIT
	fi
fi

# --- sign --------------------------------------------------------------------

for bin in "$@"; do
	if [ ! -f "$bin" ]; then
		echo "sign-clients: $bin: not a file (run \`make dist\` first)" >&2
		exit 1
	fi
	out=$(mktemp "$bin.XXXXXX")
	echo "sign-clients: signing $bin as $IDENTIFIER"
	# --for-notarization: requires a Developer ID certificate, uses a trusted
	# timestamp server, and sets the hardened-runtime flag. It does not submit
	# anything for notarization. The client is delivered over SSH (a redirected
	# download, so no com.apple.quarantine), which is why notarization is not
	# needed.
	if ! "$rcodesign" sign \
		--p12-file "$CODESIGN_P12" \
		--p12-password-file "$P12_PASS_FILE" \
		--for-notarization \
		--binary-identifier "$IDENTIFIER" \
		"$bin" "$out"; then
		rm -f "$out"
		exit 1
	fi
	mv "$out" "$bin"
done

# --- notarize (optional) -----------------------------------------------------

# A bare Mach-O cannot be stapled, so notarization runs on a ZIP wrapping the
# (now signed) binary. Opt-in via NOTARY_API_KEY_FILE; not required for the
# SSH-delivered client.
if [ -n "${NOTARY_API_KEY_FILE:-}" ]; then
	if ! command -v zip >/dev/null 2>&1 && ! command -v python3 >/dev/null 2>&1; then
		echo "sign-clients: notarization needs 'zip' or 'python3'; skipping notary-submit" >&2
		exit 1
	fi
	ntmp=$(mktemp -d "${TMPDIR:-/tmp}/notarize.XXXXXX")
	trap 'rm -rf "$ntmp"' EXIT
	for bin in "$@"; do
		zipfile=$ntmp/$(basename "$bin").zip
		echo "sign-clients: notarizing $bin (via $(basename "$zipfile"))"
		if command -v zip >/dev/null 2>&1; then
			zip -q -j "$zipfile" "$bin"
		else
			# A bare Mach-O cannot be stapled, so it is wrapped in a ZIP whose
			# single entry is the signed binary at the archive root.
			python3 -c 'import sys,zipfile; z=zipfile.ZipFile(sys.argv[1],"w",zipfile.ZIP_DEFLATED); z.write(sys.argv[2], sys.argv[3]); z.close()' \
				"$zipfile" "$bin" "$(basename "$bin")"
		fi
		"$rcodesign" notary-submit --api-key-file "$NOTARY_API_KEY_FILE" --wait "$zipfile"
	done
	rm -rf "$ntmp"
	trap - EXIT
fi

# --- refresh SHA256SUMS ------------------------------------------------------

# Signing changes the darwin client's bytes, so dist/SHA256SUMS (which the image
# ships) would otherwise pin the unsigned hash. Refreshed only when the whole
# dist/ set is present, exactly as `make dist` writes it.
if [ -f dist/SHA256SUMS ]; then
	complete=1
	for f in $DIST_FILES; do
		[ -f "dist/$f" ] || complete=0
	done
	if [ "$complete" = 1 ]; then
		if command -v sha256sum >/dev/null 2>&1; then
			sum="sha256sum"
		else
			sum="shasum -a 256"
		fi
		# Unquoted $DIST_FILES on purpose: it is a whitespace-separated list.
		( cd dist && $sum $DIST_FILES > SHA256SUMS )
		echo "sign-clients: refreshed dist/SHA256SUMS"
	else
		echo "sign-clients: dist/SHA256SUMS left as-is (dist/ is incomplete)"
	fi
fi
