#!/bin/sh
# Stub harness for scripts/play-upload.sh. There is no `flutter test` runner for
# it — run it directly:
#
#   sh scripts/test_play_upload.sh
#
# curl is stubbed (it records every argv and answers with canned Play responses)
# while python3 and openssl stay REAL, so the service-account parsing and the
# RS256 JWT signature are exercised for real — including a case that verifies
# the signature against the account's public key. The one thing this cannot
# prove is a live upload, which needs a Play service account
# (see scripts/play-upload.sh --help).
set -eu

# The operator environment must not leak in: with TUNN_PLAY_SA_FILE set in the
# session, the "unset is a no-op" case would take the upload path instead, and
# the tool overrides would point at a stub from someone else's run.
for v in TUNN_PLAY_SA_FILE TUNN_PLAY_BUNDLE TUNN_PLAY_PACKAGE TUNN_PLAY_TRACK \
	TUNN_PLAY_STATUS TUNN_PLAY_RELEASE_NOTES TUNN_PLAY_API_BASE TUNN_PLAY_TOKEN_URL \
	TUNN_PLAY_TIMEOUT PYTHON OPENSSL CURL DATE STUB_DIR STUB_LOG; do
	unset "$v"
done

repo=$(cd "$(dirname "$0")/.." && pwd)
script=$repo/scripts/play-upload.sh
work=$(mktemp -d "${TMPDIR:-/tmp}/test-play-upload.XXXXXX")
trap 'rm -rf "$work"' EXIT

bin=$work/bin
dir=$work/stub
log=$work/argv.log
mkdir -p "$bin" "$dir"
: >"$log"

fails=0
ok() { echo "ok: $1"; }
bad() {
	echo "FAIL: $1" >&2
	fails=$((fails + 1))
}
check() { # check <label> <expected> <actual>
	if [ "$2" = "$3" ]; then ok "$1"; else bad "$1 (expected '$2', got '$3')"; fi
}
contains() { # contains <label> <haystack> <needle>
	case "$2" in
	*"$3"*) ok "$1" ;;
	*) bad "$1 (missing '$3')" ;;
	esac
}

# --- fixtures -------------------------------------------------------------

# A real key, so the JWT really signs; python3 holds it in the JSON the way
# Google's downloaded key does (PEM with newlines).
openssl genrsa -out "$dir/key.pem" 2048 2>/dev/null
openssl rsa -in "$dir/key.pem" -pubout -out "$dir/pub.pem" 2>/dev/null
email=play-uploader@tunn-sh.iam.gserviceaccount.com
token_url=https://token.example/oauth2/token
python3 - "$dir/key.pem" "$dir/sa.json" "$email" "$token_url" <<'PY'
import json, sys
key = open(sys.argv[1]).read()
json.dump({"type": "service_account", "private_key": key, "client_email": sys.argv[3],
           "token_uri": sys.argv[4], "private_key_id": "0" * 40}, open(sys.argv[2], "w"))
PY
printf 'a fake bundle' >"$dir/app-release.aab"

printf '%s' '{"access_token":"stub-token","expires_in":3599}' >"$dir/token.json"
printf '%s' '{"id":"edit-1","expiryTimeSeconds":"1234"}' >"$dir/edits.json"
printf '%s' '{"versionCode":1234,"sha1":"aa","sha256":"bb"}' >"$dir/bundle.json"
printf '%s' '{"track":"production","releases":[{"status":"draft","versionCodes":["1234"]}]}' >"$dir/tracks.json"
# What the track already holds when the upload starts: one completed release.
# reset_env restores it, so a case that empties it cannot leak into the next.
readonly tracks_get_default='{"track":"production","releases":[{"status":"completed","versionCodes":["1000"],"releaseNotes":[{"language":"en-US","text":"previous"}]}]}'
printf '%s' "$tracks_get_default" >"$dir/tracks-get.json"
printf '%s' '{"id":"edit-1","track":"production"}' >"$dir/commit.json"

# --- stub curl ------------------------------------------------------------

cat >"$bin/curl" <<'STUB'
#!/bin/sh
set -eu
out=''
fmt=''
method=GET
url=''
data=''
headers=''
while [ "$#" -gt 0 ]; do
	case "$1" in
	-o) out=$2; shift 2 ;;
	-w) fmt=$2; shift 2 ;;
	-X) method=$2; shift 2 ;;
	-H) headers="$headers -H $2"; shift 2 ;;
	--max-time) shift 2 ;;
	-sS | -s | -S | -f) shift ;;
	--data-urlencode) data="$data --data-urlencode $2"; shift 2 ;;
	--data-binary) data="$data --data-binary $2"; shift 2 ;;
	--data) data="$data --data $2"; shift 2 ;;
	*) url=$1; shift ;;
	esac
done
data=$(printf '%s' "$data" | sed 's/^ *//')
printf '%s\n' "curl -X $method$headers${data:+ $data} $url" >>"$STUB_LOG"

# Keep a copy of every request body the script hands over as a file: the script
# builds them in its own temp dir and deletes them on exit, so this is the only
# way for the harness to read the payload it actually sent.
case "$url" in
*/tracks/*) slug=track ;;
*uploadType=media*) slug=bundle ;;
*) slug=other ;;
esac
for arg in $data; do
	case "$arg" in
	@*) cp "${arg#@}" "$STUB_DIR/payload.$slug" 2>/dev/null || true ;;
	esac
done

code=200
case "$url" in
*"/oauth2/token") body=$(cat "$STUB_DIR/token.json") ;;
*/edits) body=$(cat "$STUB_DIR/edits.json") ;;
*uploadType=media*) body=$(cat "$STUB_DIR/bundle.json") ;;
*/tracks/*)
	if [ "$method" = GET ]; then body=$(cat "$STUB_DIR/tracks-get.json"); else body=$(cat "$STUB_DIR/tracks.json"); fi
	;;
*:commit) body=$(cat "$STUB_DIR/commit.json") ;;
*) body='{}' ;;
esac
case "$method" in DELETE) code=204; body='' ;; esac

# Failure injection, optionally restricted to one method: a GET of a track that
# does not exist yet has to be tolerated, so a case that injects a 404 has to
# say it means the GET.
inject=1
match=$(cat "$STUB_DIR/fail_match" 2>/dev/null || true)
only=$(cat "$STUB_DIR/fail_method" 2>/dev/null || true)
[ -z "$match" ] && inject=0
if [ -n "$only" ] && [ "$only" != "$method" ]; then
	inject=0
fi
if [ "$inject" = 1 ]; then
	case "$url" in
	*"$match"*)
		code=$(cat "$STUB_DIR/fail_code")
		body=$(cat "$STUB_DIR/fail_body")
		;;
	esac
fi

[ -n "$out" ] && printf '%s' "$body" >"$out"
if [ -n "$fmt" ]; then printf '%s' "$code"; else printf '%s' "$body"; fi
exit 0
STUB
chmod 755 "$bin/curl"

reset_env() {
	for v in TUNN_PLAY_SA_FILE TUNN_PLAY_BUNDLE TUNN_PLAY_PACKAGE TUNN_PLAY_TRACK \
		TUNN_PLAY_STATUS TUNN_PLAY_RELEASE_NOTES TUNN_PLAY_API_BASE TUNN_PLAY_TOKEN_URL; do
		unset "$v"
	done
	rm -f "$dir/fail_match" "$dir/fail_code" "$dir/fail_body" "$dir/fail_method"
	printf '%s' "$tracks_get_default" >"$dir/tracks-get.json"
	printf '%s' '{"access_token":"stub-token","expires_in":3599}' >"$dir/token.json"
	: >"$log"
	export CURL="$bin/curl" STUB_DIR="$dir" STUB_LOG="$log"
	export PYTHON=python3 OPENSSL=openssl
}

run() { # run [args...] — sets $out and $rc
	set +e
	out=$(sh "$script" "$@" 2>&1)
	rc=$?
	set -e
}

reset_env
run --help
check "--help exits 0" 0 "$rc"
contains "--help documents the key path" "$out" "TUNN_PLAY_SA_FILE"

reset_env
run
check "an unset key file is a no-op exit 0" 0 "$rc"
contains "the no-op says what to set" "$out" "set the Play service-account key"
if [ -s "$log" ]; then bad "the no-op made a network call"; else ok "the no-op made no network call"; fi

reset_env
export TUNN_PLAY_SA_FILE="$dir"/sa.json TUNN_PLAY_BUNDLE="$dir"/app-release.aab TUNN_PLAY_STATUS=sideways
run
check "an unknown status exits 2" 2 "$rc"
contains "the bad status is named" "$out" "TUNN_PLAY_STATUS=sideways"

reset_env
export TUNN_PLAY_SA_FILE="$dir"/sa.json TUNN_PLAY_BUNDLE="$dir"/missing.aab
run
check "a missing bundle exits 2" 2 "$rc"
contains "the missing bundle is named" "$out" "missing.aab is not a file"

# --- happy path -----------------------------------------------------------

export TUNN_PLAY_SA_FILE="$dir"/sa.json
export TUNN_PLAY_BUNDLE="$dir"/app-release.aab
export TUNN_PLAY_RELEASE_NOTES='First API release.'
run
check "the upload exits 0" 0 "$rc"
contains "the success line names the versionCode and track" "$out" \
	"play-upload: uploaded versionCode 1234 to track production (status draft)"

calls=$(cat "$log")
# TEST_DEBUG=1 dumps the argv the script built: the first thing to look at when
# one of the assertions below fails.
[ -n "${TEST_DEBUG:-}" ] && {
	echo "--- curl argv log (happy path) ---" >&2
	cat "$log" >&2
}
base=https://androidpublisher.googleapis.com/androidpublisher/v3/applications/sh.tunn.app/edits
ubase=https://androidpublisher.googleapis.com/upload/androidpublisher/v3/applications/sh.tunn.app/edits
contains "the token request uses the jwt-bearer grant" "$calls" "grant_type=urn:ietf:params:oauth:grant-type:jwt-bearer"
contains "the edit is created before anything is uploaded" "$calls" \
	"-H Authorization: Bearer stub-token -H Content-Type: application/json --data {} $base"
contains "the bundle is uploaded as a media body" "$calls" \
	"--data-binary @$dir/app-release.aab $ubase/edit-1/bundles?uploadType=media"
# Google serves media uploads only under /upload/: without the prefix the API
# answers "Invalid JSON payload received. Unexpected token. PK..." because it
# parses the ZIP as JSON metadata (this was a real 400 before the fix).
contains "the media upload goes to the /upload/ endpoint" "$calls" "/upload/androidpublisher/v3/"
contains "the track is read before it is updated" "$calls" \
	"curl -X GET -H Authorization: Bearer stub-token $base/edit-1/tracks/production"
contains "the track PUT carries a body file" "$calls" \
	"curl -X PUT -H Authorization: Bearer stub-token -H Content-Type: application/json --data-binary @"
contains "the track PUT addresses the app's track" "$calls" \
	"/edits/edit-1/tracks/production"
contains "the edit is committed" "$calls" \
	"-H Authorization: Bearer stub-token $base/edit-1:commit"
check "every API call carries the exchanged token (not an empty one)" 5 \
	"$(grep -c 'Authorization: Bearer stub-token' "$log")"
case "$calls" in
*DELETE*) bad "a successful run deleted its edit" ;;
*) ok "a successful run keeps its committed edit" ;;
esac

# The track payload is built by the script from what the track already held, so
# read the copy the stub kept.
track_payload=$dir/payload.track
check "the track payload was sent as a file" 1 "$([ -s "$track_payload" ] && echo 1)"
check "the draft is added alongside the completed release it must not displace" \
	"production 2 [('completed', [1000]), ('draft', [1234])] new=First API release. kept=previous" \
	"$(python3 - "$track_payload" <<'PY'
import json, sys
d = json.load(open(sys.argv[1]))
rels = d["releases"]
notes = {json.dumps(r["status"]): (r.get("releaseNotes") or [{}])[0].get("text", "") for r in rels}
print(d["track"], len(rels), [(r["status"], r["versionCodes"]) for r in rels],
      "new=%s kept=%s" % (notes.get('"draft"', ""), notes.get('"completed"', "")))
PY
)"
check "every versionCode is an int (the API rejects strings)" "True" \
	"$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print(all(isinstance(c,int) for r in d["releases"] for c in r["versionCodes"]))' "$track_payload")"

# The JWT is really signed: rebuild the signing input from the logged assertion
# and verify it against the account's public key.
assertion=$(sed -n 's/.*assertion=\([^ ]*\).*/\1/p' "$log" | head -n1)
case "$assertion" in
*.*.*) ok "the token request carried a three-part JWT" ;;
*) bad "the token request carried no JWT (got '$assertion')" ;;
esac
jwt_payload=${assertion%.*}
jwt_sig=${assertion##*.}
python3 -c 'import base64,sys
s = sys.argv[1]
open(sys.argv[2], "wb").write(base64.urlsafe_b64decode(s + "=" * (-len(s) % 4)))' "$jwt_sig" "$dir/sig.der"
printf '%s' "$jwt_payload" >"$dir/signing_input"
if openssl dgst -sha256 -verify "$dir/pub.pem" -signature "$dir/sig.der" "$dir/signing_input" >/dev/null 2>&1; then
	ok "the JWT signature verifies with the service account's public key"
else
	bad "the JWT signature does not verify"
fi
claims=$(printf '%s' "${assertion#*.}" | cut -d. -f1 | tr '_-' '/+')
check "the claims name the key, the androidpublisher scope and the token endpoint as audience" \
	"$email https://www.googleapis.com/auth/androidpublisher $token_url" \
	"$(python3 -c 'import json,sys,base64
s=sys.argv[1]; s+="="*(-len(s)%4)
d=json.loads(base64.urlsafe_b64decode(s))
print(d["iss"], d["scope"], d["aud"])' "$claims")"
check "the token lives exactly one hour (Google's documented maximum)" 3600 \
	"$(python3 -c 'import json,sys,base64
s=sys.argv[1]; s+="="*(-len(s)%4)
d=json.loads(base64.urlsafe_b64decode(s))
print(d["exp"]-d["iat"])' "$claims")"

# --- status/notes are operator inputs, not constants ----------------------

reset_env
TUNN_PLAY_SA_FILE="$dir"/sa.json TUNN_PLAY_BUNDLE="$dir"/app-release.aab \
	TUNN_PLAY_TRACK=internal TUNN_PLAY_STATUS=inProgress
export TUNN_PLAY_SA_FILE TUNN_PLAY_BUNDLE TUNN_PLAY_TRACK TUNN_PLAY_STATUS
run
check "an internal/inProgress release exits 0" 0 "$rc"
contains "the success line reports the chosen track and status" "$out" \
	"versionCode 1234 to track internal (status inProgress)"
track_payload=$dir/payload.track
check "a release without notes carries no releaseNotes on the new release" "" \
	"$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["releases"][-1].get("releaseNotes",""))' "$track_payload")"

# A track that does not exist yet (a fresh custom track) answers 404, and that
# must not fail the run: there is nothing on it to retain.
reset_env
export TUNN_PLAY_SA_FILE="$dir"/sa.json TUNN_PLAY_BUNDLE="$dir"/app-release.aab
printf '%s' '/tracks/' >"$dir/fail_match"
printf '%s' 'GET' >"$dir/fail_method"
printf '%s' '404' >"$dir/fail_code"
printf '%s' '{"error":{"code":404,"message":"Track not found"}}' >"$dir/fail_body"
run
check "a track that does not exist yet is tolerated" 0 "$rc"
check "the payload then holds only the new release" "1 [('draft', [1234])]" \
	"$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print(len(d["releases"]), [(r["status"], r["versionCodes"]) for r in d["releases"]])' "$dir/payload.track")"

# --- a superseded release must not drag a shadowed code into the new one -----
#
# Real 403 from Play: "Version 1116 of this app cannot be downloaded by any
# devices as they will all receive APKs with higher version codes." A same-status
# release therefore contributes only the codes ABOVE the one being released —
# this app ships one universal APK per release, so the older code is dropped.
reset_env
printf '%s' '{"track":"alpha","releases":[{"status":"completed","versionCodes":["1116"],"releaseNotes":[{"language":"en-US","text":"previous"}]}]}' >"$dir/tracks-get.json"
TUNN_PLAY_SA_FILE="$dir"/sa.json TUNN_PLAY_BUNDLE="$dir"/app-release.aab \
	TUNN_PLAY_TRACK=alpha TUNN_PLAY_STATUS=completed TUNN_PLAY_RELEASE_NOTES="new build"
export TUNN_PLAY_SA_FILE TUNN_PLAY_BUNDLE TUNN_PLAY_TRACK TUNN_PLAY_STATUS TUNN_PLAY_RELEASE_NOTES
run
check "a completed release over a lower completed code exits 0" 0 "$rc"
check "the shadowed code is not carried into the new release" \
	"alpha 1 [('completed', [1234])]" \
	"$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print(d["track"], len(d["releases"]), [(r["status"], r["versionCodes"]) for r in d["releases"]])' "$dir/payload.track")"
check "the new release still carries its own notes" "new build" \
	"$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["releases"][0]["releaseNotes"][0]["text"])' "$dir/payload.track")"

# A code ABOVE the one being released is not shadowed by it, so it is still
# carried: that is the multi-APK case the carrying exists for.
reset_env
printf '%s' '{"track":"alpha","releases":[{"status":"completed","versionCodes":["2000"]}]}' >"$dir/tracks-get.json"
export TUNN_PLAY_SA_FILE="$dir"/sa.json TUNN_PLAY_BUNDLE="$dir"/app-release.aab \
	TUNN_PLAY_TRACK=alpha TUNN_PLAY_STATUS=completed
run
check "a code above the released one is still carried" \
	"alpha 1 [('completed', [1234, 2000])]" \
	"$(python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print(d["track"], len(d["releases"]), [(r["status"], r["versionCodes"]) for r in d["releases"]])' "$dir/payload.track")"

# --- failure paths --------------------------------------------------------

reset_env
export TUNN_PLAY_SA_FILE="$dir"/sa.json TUNN_PLAY_BUNDLE="$dir"/app-release.aab
printf '%s' '/bundles' >"$dir/fail_match"
printf '%s' '403' >"$dir/fail_code"
printf '%s' '{"error":{"code":403,"message":"bundle rejected: versionCode 1234 has already been used"}}' >"$dir/fail_body"
run
check "a rejected upload exits non-zero" 1 "$rc"
contains "the rejection names the HTTP status" "$out" "-> HTTP 403"
contains "the rejection prints Play's own message" "$out" "has already been used"
case "$(cat "$log")" in
*"curl -X DELETE"*) ok "a failed run deletes its edit" ;;
*) bad "a failed run left its edit behind" ;;
esac
case "$out" in
*"play-upload: uploaded"*) bad "a failed run still printed the success line" ;;
*) ok "a failed run prints no success line" ;;
esac

reset_env
export TUNN_PLAY_SA_FILE="$dir"/sa.json TUNN_PLAY_BUNDLE="$dir"/app-release.aab
printf '%s' '/oauth2/token' >"$dir/fail_match"
printf '%s' '401' >"$dir/fail_code"
printf '%s' '<html>gateway error</html>' >"$dir/fail_body"
run
check "a rejected token exchange exits non-zero" 1 "$rc"
contains "the token failure names the HTTP status" "$out" "-> HTTP 401"
contains "the token failure prints the body it actually got" "$out" "gateway error"

# A 200 that carries no token is a different failure — the one a key whose API
# is not enabled produces.
reset_env
export TUNN_PLAY_SA_FILE="$dir"/sa.json TUNN_PLAY_BUNDLE="$dir"/app-release.aab
printf '%s' '{}' >"$dir/token.json"
run
check "a token response without an access token fails" 1 "$rc"
contains "the empty-token failure says what to check" "$out" "returned no access token"

reset_env
printf '%s' '{"private_key":"x"}' >"$dir/no-email.json"
export TUNN_PLAY_SA_FILE="$dir"/no-email.json TUNN_PLAY_BUNDLE="$dir"/app-release.aab
run
if [ "$rc" -ne 0 ]; then ok "a key without client_email fails"; else bad "a key without client_email exited $rc"; fi

echo
if [ "$fails" -eq 0 ]; then
	echo "test_play_upload: all cases passed"
else
	echo "test_play_upload: $fails failure(s)" >&2
	exit 1
fi
