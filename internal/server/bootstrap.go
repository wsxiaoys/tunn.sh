package server

import (
	"fmt"
	"strings"
)

// ── bootstrapper ───────────────────────────────────────────────────────────

// shq single-quotes s for POSIX sh.
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

const noClientScript = "#!/bin/sh\necho 'tunn.sh: this server has no tunn client binary to hand out' >&2\nexit 1\n"

// clientLink is the POSIX sh fragment that puts the client on PATH by linking
// $HOME/.local/bin/tunn -> $cache/tunn. Both served installers use it
// (`ssh tunn.sh connect | sh` and `ssh tunn.sh install | sh`); `bin` (the
// client path under `cache`) must already be set.
//
// The link points at the stable cache path, so an in-place upgrade (the `mv -f`
// onto $cache/tunn) never dangles it — and the client still self-updates,
// because `tunn _sync` resolves os.Executable() through the link back to
// $cache/tunn. $cache/tunn itself stays a regular file: macOS keys folder
// access (TCC) on that path, and the updater refuses a symlinked $cache/tunn.
//
// It never clobbers what it did not create. A real dev/package-managed binary,
// or another tool's link, is left alone: only an absent name is created, and
// only a link that already points into the tunn cache (or dangles) is
// re-pointed. A missing client links nothing, so a failed install never lands a
// dangling `tunn` on PATH.
const clientLink = `# Put tunn on PATH: link ~/.local/bin/tunn at the stable cache path.
if [ -x "$bin" ]; then
  link=${HOME:-}/.local/bin/tunn
  if [ -L "$link" ]; then
    cur=$(readlink "$link" 2>/dev/null || :)
    case "$cur" in
      "$bin"|"$cache"/*|"") rm -f "$link"; ln -s "$bin" "$link" 2>/dev/null || : ;;
    esac
  elif [ ! -e "$link" ]; then
    mkdir -p "${link%/*}" 2>/dev/null || :
    ln -s "$bin" "$link" 2>/dev/null || :
  fi
fi
`

// unixCleanupOld drops the versioned tunn-<sha256> copies older tunn.sh left
// behind; each was a separate app to macOS, so they piled up in the privacy list.
const unixCleanupOld = `# Drop the versioned tunn-<sha256> copies older tunn.sh left behind; each was
# a separate app to macOS, so they piled up in the privacy list.
for old in "$cache"/tunn-*; do
  [ -f "$old" ] || continue
  name=${old##*/}
  suffix=${name#tunn-}
  if [ ${#suffix} -eq 64 ]; then rm -f "$old"; fi
done
`

const unixBestEffortVerify = `      got=$(sha256_of "$tmp")
      if [ -z "$got" ] || [ "$got" = "$sum" ]; then
        chmod 755 "$tmp"; mv -f "$tmp" "$bin"
      else
        echo "tunn.sh: checksum mismatch for tunn client; keeping the relay path" >&2
      fi
    else
      echo "tunn.sh: could not fetch the tunn client; the ssh config falls back to the relay" >&2
    fi`

func unixPlatformCases(clients *clientSet) (string, []string) {
	var cases strings.Builder
	var available []string
	if clients == nil {
		return "", nil
	}
	for _, platform := range clients.platforms {
		if strings.HasPrefix(platform, "windows/") {
			continue
		}
		sum := clients.byPlatform[platform].sum()
		if sum == "" {
			continue
		}
		available = append(available, platform)
		fmt.Fprintf(&cases, "  %s) sum=%s ;;\n", shq(platform), sum)
	}
	return cases.String(), available
}

func unixBestEffortHTTPFetch(urlExpr string) string {
	return `    url=` + urlExpr + `
    echo "tunn.sh: fetching tunn client ($platform)" >&2
    fetch_ok=0
    if command -v curl >/dev/null 2>&1; then
      if curl -fsSL "$url" -o "$tmp" 2>/dev/null; then fetch_ok=1; fi
    elif command -v wget >/dev/null 2>&1; then
      if wget -qO "$tmp" "$url" 2>/dev/null; then fetch_ok=1; fi
    else
      echo "tunn.sh: neither curl nor wget is installed" >&2
    fi
    if [ "$fetch_ok" = 1 ]; then
` + unixBestEffortVerify
}

func unixBestEffortInstallScript(cases, fetchBlock, postInstall, warmLine string) string {
	return `ssh_cmd=${TUNN_SSH:-ssh}
cache=${TUNN_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/tunn.sh}
os=$(uname -s | tr 'A-Z' 'a-z')
case $(uname -m) in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) arch= ;;
esac
platform="$os/$arch"
sum=
case "$platform" in
` + cases + `esac
if [ -n "$sum" ]; then
  sha256_of() {
    if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -d' ' -f1
    elif command -v shasum >/dev/null 2>&1; then shasum -a 256 "$1" | cut -d' ' -f1
    fi
  }
  bin="$cache/tunn"
  if [ -x "$bin" ] && [ ! -L "$bin" ] && [ "$(sha256_of "$bin")" = "$sum" ]; then
    :
  else
    mkdir -p "$cache"
    tmp="$bin.tmp.$$"
    trap 'rm -f "$tmp"' EXIT
` + fetchBlock + `
    trap - EXIT
    rm -f "$tmp"
  fi
` + postInstall + `fi
` + warmLine
}

// clientInstallScript builds the POSIX sh block shared by both served
// installers: it detects the node's OS/arch, fetches the matching `tunn` client
// over ssh itself (no curl needed), verifies its checksum, installs it at the
// single stable path $cache/tunn, links it onto PATH (clientLink) and pre-warms
// the persistent signal stream (see clientLink for why the path is stable).
// Keeping it in one place means a fix (e.g. the _signal --warm relay) lands in
// both `connect | sh` and `install | sh` at once instead of drifting.
//
// strict selects the failure mode. The `connect` bootstrapper is strict: an
// unsupported platform, a platform no client is served for, or a download /
// checksum failure exits 1 — it goes on to exec the client. The `install`
// dial installer is best effort: it warns and falls back to writing a
// ProxyJump block. ok reports whether at least one platform is
// servable; the strict caller prints noClientScript when it is not.
//
// binExpr is the shell word naming the installed client in the warm line:
// `"$bin"` for the bootstrapper (which sets bin itself), `"$cache/tunn"` for
// the dial installer.
func clientInstallScript(pub Public, clients *clientSet, dlBaseURL string, strict bool, binExpr string) (string, bool) {
	cases, available := unixPlatformCases(clients)
	if len(available) == 0 && strict {
		return "", false
	}
	dlBaseURL = strings.TrimRight(dlBaseURL, "/")
	sshArgs := pub.Host
	if pub.Port != "22" && pub.Port != "" {
		sshArgs = "-p " + pub.Port + " " + pub.Host
	}
	relay := shq(pub.Jump())
	warmLine := `# Warm the persistent signal stream (best effort, non-blocking) so the first
# caller resolve/punch is fast; a failure here is ignored.
if [ -x ` + binExpr + ` ]; then TUNN_SSH=$ssh_cmd TUNN_CACHE=$cache ` + binExpr + ` _signal --relay ` + relay + ` --warm >/dev/null 2>&1 || true; fi
`

	if !strict {
		var fetchBlock string
		if dlBaseURL != "" {
			fetchBlock = unixBestEffortHTTPFetch(shq(dlBaseURL) + `"/tunn-$os-$arch"`)
		} else {
			fetchBlock = `    echo "tunn.sh: fetching tunn client ($platform)" >&2
    if $ssh_cmd ` + sshArgs + ` download "$platform" </dev/null > "$tmp" 2>/dev/null; then
` + unixBestEffortVerify
		}
		return unixBestEffortInstallScript(cases, fetchBlock, clientLink, warmLine), true
	}

	var strictFetch string
	if dlBaseURL != "" {
		strictFetch = `  url=` + shq(dlBaseURL) + `"/tunn-$os-$arch"
  echo "tunn.sh: fetching tunn client ($platform)" >&2
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$url" -o "$tmp"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO "$tmp" "$url"
  else
    echo "tunn.sh: neither curl nor wget is installed" >&2; exit 1
  fi`
	} else {
		strictFetch = `  echo "tunn.sh: fetching tunn client ($platform)" >&2
  $ssh_cmd ` + sshArgs + ` download "$platform" </dev/null > "$tmp"`
	}

	return `ssh_cmd=${TUNN_SSH:-ssh}
cache=${TUNN_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/tunn.sh}
os=$(uname -s | tr 'A-Z' 'a-z')
case $(uname -m) in
  x86_64|amd64) arch=amd64 ;;
  aarch64|arm64) arch=arm64 ;;
  *) echo "tunn.sh: unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac
platform="$os/$arch"
case "$platform" in
` + cases + `  *) echo "tunn.sh: no tunn client for $platform (available: ` + strings.Join(available, ", ") + `)" >&2; exit 1 ;;
esac
# Install to one stable path, not tunn-<sha256>: macOS ties folder access
# (TCC) to the executable path, so a versioned name read as a new app on every
# upgrade and it re-asked for Desktop/Documents/Downloads. A legacy install
# left $cache/tunn a symlink, so resolve it to a real file too.
sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -d' ' -f1
  elif command -v shasum >/dev/null 2>&1; then shasum -a 256 "$1" | cut -d' ' -f1
  fi
}
bin="$cache/tunn"
need=1
if [ -x "$bin" ] && [ ! -L "$bin" ] && [ "$(sha256_of "$bin")" = "$sum" ]; then
  need=0
fi
if [ "$need" = 1 ]; then
  mkdir -p "$cache"
  tmp="$bin.tmp.$$"
  trap 'rm -f "$tmp"' EXIT
` + strictFetch + `
  got=$(sha256_of "$tmp")
  if [ -n "$got" ] && [ "$got" != "$sum" ]; then
    echo "tunn.sh: checksum mismatch for tunn client" >&2; exit 1
  fi
  chmod 755 "$tmp"
  mv -f "$tmp" "$bin"
  trap - EXIT
fi
` + unixCleanupOld + clientLink + warmLine, true
}

// clientInstallScriptHTTP builds the best-effort POSIX sh fetch preamble for
// `GET /install.sh`: it detects OS/arch, downloads the binary from
// `<dlBaseURL>/tunn-$os-$arch` (or `<reqBaseURL>/dl/$os/$arch` when dlBaseURL
// is empty) via curl (falling back to wget) without needing ssh, verifies its
// SHA-256 checksum, installs it at $cache/tunn, cleans up old versioned copies,
// and links ~/.local/bin/tunn.
func clientInstallScriptHTTP(clients *clientSet, dlBaseURL, reqBaseURL string) string {
	cases, _ := unixPlatformCases(clients)
	dlBaseURL = strings.TrimRight(dlBaseURL, "/")
	reqBaseURL = strings.TrimRight(reqBaseURL, "/")
	urlExpr := shq(reqBaseURL) + `"/dl/$os/$arch"`
	if dlBaseURL != "" {
		urlExpr = shq(dlBaseURL) + `"/tunn-$os-$arch"`
	}
	return unixBestEffortInstallScript(cases, unixBestEffortHTTPFetch(urlExpr), unixCleanupOld+clientLink, "")
}

// bootstrapScript is the POSIX sh printed by `ssh tunn.sh connect`. It
// detects the node's OS/arch, fetches the matching `tunn` client over ssh
// itself (no curl needed), verifies its checksum, and execs the client:
// `tunn connect` (onboard + install the autostart unit), or `tunn _daemon`
// (foreground loop) when the caller passed --foreground.
// The client lives at a single stable path, `$cache/tunn`, so an upgrade
// replaces it in place (see the install block for why).
//
// TUNN_SSH overrides the ssh command (default "ssh"), e.g.
// `ssh tunn.sh connect | TUNN_SSH='ssh -i ~/.ssh/node' sh`; TUNN_SHELL is
// the --shell default (the connect flag wins).
func bootstrapScript(pub Public, clients *clientSet, dlBaseURL string, opts connectOpts) string {
	fetch, ok := clientInstallScript(pub, clients, dlBaseURL, true, `"$bin"`)
	if !ok {
		return noClientScript
	}
	// The bootstrapper execs `connect` when local enrollment is deferred
	// (--enroll-ticket or --code) or in normal install mode, and `_daemon`
	// when an already-enrolled node asked for --foreground (debug/CI).
	deferredEnroll := opts.enrollTicket != "" || opts.code != ""
	verb := "connect"
	if opts.foreground && !deferredEnroll {
		verb = "_daemon"
	}
	var extra strings.Builder
	if opts.foreground && deferredEnroll {
		extra.WriteString(" --foreground")
	}
	if opts.enrollTicket != "" {
		extra.WriteString(" --enroll-ticket ")
		extra.WriteString(shq(opts.enrollTicket))
	}
	if opts.code != "" {
		extra.WriteString(" --code ")
		extra.WriteString(shq(formatConnectCode(opts.code)))
	}
	if deferredEnroll && opts.name != "" {
		extra.WriteString(" --name ")
		extra.WriteString(shq(opts.name))
	}
	if opts.shell != "" {
		extra.WriteString(" --shell ")
		extra.WriteString(shq(opts.shell))
	}
	return `#!/bin/sh
# tunn.sh bootstrapper — pipe me to sh:  ` + pub.SSH() + ` connect | sh
set -eu
` + fetch + `TUNN_SSH=$ssh_cmd TUNN_CACHE=$cache exec "$bin" ` + verb + ` --relay ` + shq(pub.Jump()) + extra.String() + "\n"
}

// deniedScript tells an unauthorized machine how to get authorized.
func deniedScript(pub Public, key string) string {
	return `#!/bin/sh
cat >&2 <<'EOF'
tunn.sh: this machine's SSH key is not authorized as a node.
Authorize it from the room's TUI (a device key, ` + pub.SSH() + `, [1] nodes → a):

  ` + key + `

Or join with an invite code minted there ([1] nodes → i):

  ` + pub.SSH() + ` connect --code <code> | sh

EOF
exit 1
`
}

// inviteErrorScript tells a machine why its invite did not go through, and
// how to try again.
func inviteErrorScript(pub Public, reason string) string {
	return `#!/bin/sh
cat >&2 <<'EOF'
tunn.sh: ` + reason + `
Mint an invite code in the room's TUI (a device key, ` + pub.SSH() + `, [1] nodes → i), then run:

  ` + pub.SSH() + ` connect --code <code> | sh

EOF
exit 1
`
}

// alreadyNodeScript tells a machine that is already enrolled as a node why
// `connect --code` was refused without consuming the invite code.
func alreadyNodeScript(pub Public, roomID, nodeName string) string {
	nodeDesc := "a node"
	removeTarget := "this node"
	if nodeName != "" {
		nodeDesc = "node " + nodeName
		removeTarget = "node " + nodeName
	}
	return `#!/bin/sh
cat >&2 <<'EOF'
tunn.sh: this machine's SSH key is already enrolled as ` + nodeDesc + ` in room ` + roomID + `.
An SSH key can only belong to one room, so --code was not used.

To reinstall or reconnect it in room ` + roomID + `, run:

  ` + pub.SSH() + ` connect | sh

To move it to a different room, remove ` + removeTarget + ` (or close room ` + roomID + `) in room ` + roomID + `'s TUI first, then re-run the invite command.

EOF
exit 1
`
}
