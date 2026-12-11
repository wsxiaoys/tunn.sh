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
                         "What's new" text for en-US (optional). Only en-US is
                         written; every other locale keeps whatever Play already
                         holds, and a release carrying no notes at all keeps the
                         previous ones.
  TUNN_PLAY_TIMEOUT      Per-request timeout in seconds (default: 600).
  TUNN_PLAY_API_BASE     API base (default:
                         https://androidpublisher.googleapis.com/androidpublisher/v3)
  TUNN_PLAY_UPLOAD_BASE  Media-upload base (default: the API base with /upload/
                         inserted after the host — Google serves media uploads
                         there, and sending the bundle to the ordinary endpoint
                         makes it parse the ZIP as JSON).
  TUNN_PLAY_TOKEN_URL    OAuth2 token endpoint (default: the service account's
                         own token_uri).

What is already on the track is retained: a release with the same status as
this one is superseded, and it carries only the version codes HIGHER than the
one being released — Play refuses a commit that lists a code every device will
shadow with a higher one ("Version N of this app cannot be downloaded by any
devices as they will all receive APKs with higher version codes", HTTP 403), so
a single-APK release drops the older code. Every other release — a draft staged
beside the completed release still serving users, for instance — is left in
place. Play drops any version code a track update omits.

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

# Google's media uploads live under a /upload/ path prefix. Without it the
# bundle goes to the ordinary JSON endpoint and the API parses the ZIP as JSON
# metadata: "Invalid JSON payload received. Unexpected token. PK\x03\x04…"
# (learned from a real run — no stub can know this). Derived from the API base
# so a custom TUNN_PLAY_API_BASE (which must carry its scheme) keeps working.
upload_base=${TUNN_PLAY_UPLOAD_BASE:-}
if [ -z "$upload_base" ]; then
	case "$api_base" in
	*://*/*)
		rest=${api_base#*://}
		upload_base="${api_base%%://*}://${rest%%/*}/upload/${rest#*/}"
		;;
	*)
		echo "play-upload: TUNN_PLAY_API_BASE must include a scheme and a path (got '$api_base'); set TUNN_PLAY_UPLOAD_BASE instead" >&2
		exit 2
		;;
	esac
fi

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
exp=$((iat + 3600)) # exactly Google's documented one-hour maximum, counted from the backdated iat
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

token_code=$("$curl" -sS --max-time "$timeout" -o "$work/token.json" -w '%{http_code}' -X POST \
	--data-urlencode "grant_type=urn:ietf:params:oauth:grant-type:jwt-bearer" \
	--data-urlencode "assertion=$jwt" "$token_url")
# A gateway in front of the token endpoint answers with HTML, not JSON, so the
# status is checked before the body is parsed.
if [ "$token_code" -lt 200 ] || [ "$token_code" -ge 300 ]; then
	echo "play-upload: POST $token_url -> HTTP $token_code" >&2
	cat "$work/token.json" >&2
	echo >&2
	exit 1
fi
token=$("$python" -c 'import json,sys; d=json.load(open(sys.argv[1])); print(d.get("access_token") or "")' "$work/token.json")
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

request POST "$api_base/applications/$package/edits" -H 'Content-Type: application/json' --data '{}'
edit=$("$python" -c 'import json,sys; print(json.load(open(sys.argv[1])).get("id") or "")' "$work/body.json")
[ -n "$edit" ] || {
	echo "play-upload: no edit id in Play's response" >&2
	exit 1
}

# uploadType=media sends the bundle as the raw body: no multipart, no base64.
request POST "$upload_base/applications/$package/edits/$edit/bundles?uploadType=media" \
	-H 'Content-Type: application/octet-stream' --data-binary "@$bundle"
version_code=$("$python" -c 'import json,sys; print(json.load(open(sys.argv[1])).get("versionCode") or "")' "$work/body.json")
[ -n "$version_code" ] || {
	echo "play-upload: Play accepted the upload but returned no versionCode" >&2
	exit 1
}

# A PUT to a track REPLACES its release set, and Play drops every version code
# the body omits — Google's Track.Release documents versionCodes as "must
# include version codes to retain from previous releases". So read the track
# first and carry over what is already there:
#   * a release with the SAME status as the one being sent is superseded (its
#     codes are carried into the new release — that is what a re-release is);
#   * every other release is kept as its own entry, so staging a draft cannot
#     displace the completed release that is currently serving users.
# A track that does not exist yet answers 404 and simply has nothing to retain.
track_code=$("$curl" -sS --max-time "$timeout" -o "$work/track-before.json" -w '%{http_code}' \
	-X GET -H "Authorization: Bearer $token" "$api_base/applications/$package/edits/$edit/tracks/$track")
case "$track_code" in
200) ;;
404) printf '%s' '{}' >"$work/track-before.json" ;;
*)
	echo "play-upload: GET $api_base/applications/$package/edits/$edit/tracks/$track -> HTTP $track_code" >&2
	cat "$work/track-before.json" >&2
	echo >&2
	exit 1
	;;
esac

"$python" - "$work/track-before.json" "$track" "$status" "$version_code" "$notes" <<'PY' >"$work/track.json"
import json, sys
before, track, status, version_code, notes = sys.argv[1:6]
try:
    existing = json.load(open(before)).get("releases") or []
except (ValueError, AttributeError):
    existing = []
carried, keep = [], []
for release in existing:
    codes = [int(code) for code in release.get("versionCodes") or []]
    if not codes:
        continue
    entry = {"status": release.get("status") or "completed", "versionCodes": codes}
    if release.get("releaseNotes"):
        entry["releaseNotes"] = release["releaseNotes"]
    if entry["status"] == status:
        # A superseded release contributes only the codes ABOVE the one being
        # released: carrying a lower code is refused at commit ("Version N of
        # this app cannot be downloaded by any devices as they will all receive
        # APKs with higher version codes", HTTP 403). One universal APK per
        # release therefore drops the older code, which is what a re-release is.
        carried += [code for code in codes if code > int(version_code)]
    else:
        keep.append(entry)
new = {"status": status, "versionCodes": sorted(set(carried) | {int(version_code)})}
if notes:
    new["releaseNotes"] = [{"language": "en-US", "text": notes}]
keep.append(new)
json.dump({"track": track, "releases": keep}, sys.stdout)
PY

request PUT "$api_base/applications/$package/edits/$edit/tracks/$track" \
	-H 'Content-Type: application/json' --data-binary "@$work/track.json"

request POST "$api_base/applications/$package/edits/$edit:commit"
edit=''

# The workflow asserts this exact line: a green job that uploaded nothing is the
# failure mode worth guarding against.
echo "play-upload: uploaded versionCode $version_code to track $track (status $status)"
