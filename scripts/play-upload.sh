#!/bin/sh
# Upload a built .aab to Google Play through the Play Developer API.
#
# Operator-local, in the shape of scripts/release-ios.sh and
# scripts/sign-clients.sh: the service-account key is only ever a *path* in the
# environment, and with that environment unset the script is a no-op that exits
# 0. Nothing here prints the key, and the machine-generated JSON is written to a
# private temp dir.
#
# Why: the first bundle of an app must be uploaded by hand (that upload is what
# binds the upload key to the app), and after that a manual upload means a human
# dragging a 120 MB file through a browser for every release. The API path is
# four calls — create an edit, upload the bundle, point a track at it, commit —
# and an uncommitted edit is discarded by Play, so an interrupted run leaves no
# half-release behind.
#
# Usage:
#   TUNN_PLAY_SA_FILE=/path/service-account.json \
#   TUNN_PLAY_BUNDLE=flutter/build/app/outputs/bundle/release/app-release.aab \
#   TUNN_PLAY_TRACK=production TUNN_PLAY_STATUS=draft \
#     scripts/play-upload.sh
#
# The service account needs the Play Console "Release to testing tracks" and
# "Release to production" app permissions (Play Console -> Users and
# permissions), and the Play Developer API must be enabled on its Cloud project.
set -eu

usage() {
	cat <<'EOF'
Upload a built .aab to Google Play through the Play Developer API.

Usage:
  TUNN_PLAY_SA_FILE=... TUNN_PLAY_BUNDLE=... scripts/play-upload.sh

Environment:
  TUNN_PLAY_SA_FILE      Path to the service-account JSON key (required: with
                         this unset the script is a no-op and exits 0).
  TUNN_PLAY_BUNDLE       Path to the .aab to upload (required).
  TUNN_PLAY_PACKAGE      Application id (default: sh.tunn.app).
  TUNN_PLAY_TRACK        Track to release on (default: production). Any track
                         the account can release to, e.g. internal, alpha,
                         beta, or a custom closed-testing track id.
  TUNN_PLAY_STATUS       Release status (default: draft), one of:
                           draft       staged, a human clicks Roll out;
                           inProgress  goes live as soon as it commits;
                           completed   fully rolled out;
                           halted      live but not served to new users.
  TUNN_PLAY_RELEASE_NOTES
                         "What's new" text for en-US (optional). Play keeps the
                         previous notes when a release carries none.
  TUNN_PLAY_TIMEOUT      Per-request timeout in seconds (default: 600).
  TUNN_PLAY_API_BASE     API base (default:
                         https://androidpublisher.googleapis.com/androidpublisher/v3)
  TUNN_PLAY_TOKEN_URL    OAuth2 token endpoint (default: the service account's
                         own token_uri).

Tool overrides (used by the stub harness): PYTHON, OPENSSL, CURL, DATE.

Exit status: 0 on success or when TUNN_PLAY_SA_FILE is unset; non-zero on a
validation or API failure, printing Play's response body.
EOF
}

python=${PYTHON:-python3}
openssl=${OPENSSL:-openssl}
curl=${CURL:-curl}
date=${DATE:-date}

sa_file=${TUNN_PLAY_SA_FILE:-}
bundle=${TUNN_PLAY_BUNDLE:-}
package=${TUNN_PLAY_PACKAGE:-sh.tunn.app}
track=${TUNN_PLAY_TRACK:-production}
status=${TUNN_PLAY_STATUS:-draft}
notes=${TUNN_PLAY_RELEASE_NOTES:-}
timeout=${TUNN_PLAY_TIMEOUT:-600}
api_base=${TUNN_PLAY_API_BASE:-https://androidpublisher.googleapis.com/androidpublisher/v3}

case "${1:-}" in
--help | -h)
	usage
	exit 0
	;;
'') ;;
*)
	echo "play-upload: unexpected argument '$1' (see --help)" >&2
	exit 2
	;;
esac

if [ -z "$sa_file" ]; then
	echo "play-upload: set the Play service-account key (see scripts/play-upload.sh --help) to upload."
	exit 0
fi

[ -f "$sa_file" ] || {
	echo "play-upload: TUNN_PLAY_SA_FILE=$sa_file is not a file" >&2
	exit 2
}
[ -n "$bundle" ] || {
	echo "play-upload: TUNN_PLAY_BUNDLE is required" >&2
	exit 2
}
[ -f "$bundle" ] || {
	echo "play-upload: TUNN_PLAY_BUNDLE=$bundle is not a file" >&2
	exit 2
}

case "$status" in
draft | inProgress | completed | halted) ;;
*)
	echo "play-upload: TUNN_PLAY_STATUS=$status: expected draft, inProgress, completed or halted" >&2
	exit 2
	;;
esac

for tool in "$python" "$openssl" "$curl"; do
	command -v "$tool" >/dev/null 2>&1 || {
		echo "play-upload: '$tool' not found on PATH" >&2
		exit 2
	}
done

work=$(mktemp -d "${TMPDIR:-/tmp}/play-upload.XXXXXX")
cleanup() {
	rm -rf "$work"
}
trap cleanup EXIT HUP INT TERM

# Pull the three fields out of the key without ever echoing the private key:
# python3 (already required by the repo's release tooling) writes the PEM to a
# private file and prints the other two on one line. jq is not assumed — nothing
# in this repo depends on it.
"$python" - "$sa_file" "$work/key.pem" <<'PY' >"$work/sa.txt"
import json, sys
sa = json.load(open(sys.argv[1]))
with open(sys.argv[2], "w") as fh:
    fh.write(sa["private_key"])
# A space separates the two fields: neither an address nor a URL carries one.
print("%s %s" % (sa["client_email"], sa.get("token_uri") or ""))
PY
chmod 600 "$work/key.pem"
sa_line=$(cat "$work/sa.txt")
email=${sa_line%% *}
token_url=${TUNN_PLAY_TOKEN_URL:-${sa_line#* }}
[ -n "$email" ] || {
	echo "play-upload: no client_email in $sa_file" >&2
	exit 2
}
[ -n "$token_url" ] || token_url=https://oauth2.googleapis.com/token

b64url() {
	"$openssl" base64 -A | tr '+/' '-_' | tr -d '='
}

# A service-account grant: RS256 JWT, then exchange it for an access token. The
# scope is the one androidpublisher accepts; the token lives only in this
# process's environment, never on disk.
now=$("$date" +%s)
iat=$((now - 60)) # backdated: a runner clock a few seconds ahead of Google's is otherwise rejected
exp=$((now + 3600))
header=$(printf '%s' '{"alg":"RS256","typ":"JWT"}' | b64url)
claims=$("$python" -c 'import json,sys; print(json.dumps({"iss":sys.argv[1],"scope":"https://www.googleapis.com/auth/androidpublisher","aud":sys.argv[2],"iat":int(sys.argv[3]),"exp":int(sys.argv[4])},separators=(",",":")))' \
	"$email" "$token_url" "$iat" "$exp" | b64url)
signing_input="$header.$claims"
signature=$(printf '%s' "$signing_input" | "$openssl" dgst -sha256 -sign "$work/key.pem" | b64url)
jwt="$signing_input.$signature"

request() {
	# request METHOD URL [curl args...] — writes the body to $work/body.json and
	# fails the run with Play's own response body on a non-2xx.
	_method=$1
	_url=$2
	shift 2
	if ! _code=$("$curl" -sS --max-time "$timeout" -o "$work/body.json" -w '%{http_code}' \
		-X "$_method" -H "Authorization: Bearer $token" "$@" "$_url"); then
		echo "play-upload: $_method $_url: curl failed" >&2
		exit 1
	fi
	if [ "$_code" -lt 200 ] || [ "$_code" -ge 300 ]; then
		echo "play-upload: $_method $_url -> HTTP $_code" >&2
		cat "$work/body.json" >&2
		echo >&2
		exit 1
	fi
}

token=$("$curl" -sS --max-time "$timeout" -X POST \
	--data-urlencode "grant_type=urn:ietf:params:oauth:grant-type:jwt-bearer" \
	--data-urlencode "assertion=$jwt" "$token_url" |
	"$python" -c 'import json,sys; d=json.load(sys.stdin); print(d.get("access_token") or "")')
if [ -z "$token" ]; then
	echo "play-upload: $token_url returned no access token (check the key, clock and API enablement)" >&2
	exit 1
fi

# An uncommitted edit disappears on its own; deleting it on failure just makes
# the Console cleaner for whoever looks next.
edit=''
release_edit() {
	if [ -n "$edit" ]; then
		"$curl" -sS --max-time "$timeout" -o /dev/null -X DELETE \
			-H "Authorization: Bearer $token" "$api_base/applications/$package/edits/$edit" || true
	fi
}
trap 'release_edit; cleanup' EXIT HUP INT TERM

request POST "$api_base/applications/$package/edits"
edit=$("$python" -c 'import json,sys; print(json.load(open(sys.argv[1])).get("id") or "")' "$work/body.json")
[ -n "$edit" ] || {
	echo "play-upload: no edit id in Play's response" >&2
	exit 1
}

# uploadType=media sends the bundle as the raw body: no multipart, no base64.
request POST "$api_base/applications/$package/edits/$edit/bundles?uploadType=media" \
	-H 'Content-Type: application/octet-stream' --data-binary "@$bundle"
version_code=$("$python" -c 'import json,sys; print(json.load(open(sys.argv[1])).get("versionCode") or "")' "$work/body.json")
[ -n "$version_code" ] || {
	echo "play-upload: Play accepted the upload but returned no versionCode" >&2
	exit 1
}

"$python" - "$track" "$status" "$version_code" "$notes" <<'PY' >"$work/track.json"
import json, sys
track, status, version_code, notes = sys.argv[1:5]
release = {"status": status, "versionCodes": [int(version_code)]}
if notes:
    release["releaseNotes"] = [{"language": "en-US", "text": notes}]
json.dump({"track": track, "releases": [release]}, sys.stdout)
PY

request PUT "$api_base/applications/$package/edits/$edit/tracks/$track" \
	-H 'Content-Type: application/json' --data-binary "@$work/track.json"

request POST "$api_base/applications/$package/edits/$edit:commit"
edit=''

# The workflow asserts this exact line: a green job that uploaded nothing is the
# failure mode worth guarding against.
echo "play-upload: uploaded versionCode $version_code to track $track (status $status)"
