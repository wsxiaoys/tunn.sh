package server

import (
	"fmt"
	"strings"

	"charm.land/ssh"

	"tunn.sh/internal/sshconfig"
)

// cmdSSHConfig prints a self-contained POSIX sh installer for the managed ssh
// config block. A machine with no `tunn` binary (a room owner that is not a
// node) runs `ssh tunn.sh ssh-config | sh` to get the short
// `ssh tunn.sh+<name>` form. No IdentityFile: the caller is not enrolling a
// node, so the block is just `Host tunn.sh+*` → `ProxyJump tunn.sh`.
//
// With --dial it prints the `ProxyCommand` mode instead: the same block, but
// `Host <relay>+*` runs the tunn `dial` agent (LAN direct, relay fallback). The
// installer first fetches the client to `$cache/tunn` (reusing the `connect`
// bootstrapper's download + sha256 path), because a ProxyCommand cannot point
// at a binary that is not there; a missing or un-fetchable client is not fatal
// — the block's guard degrades to `ssh -W`.
func (s *Server) cmdSSHConfig(sess ssh.Session, args []string) int {
	dial := false
	switch {
	case len(args) == 0:
	case len(args) == 1 && args[0] == "--dial":
		dial = true
	default:
		fmt.Fprintln(sess.Stderr(), "tunn.sh: usage: ssh-config [--dial]")
		return 2
	}
	if !dial {
		fmt.Fprint(sess, sshconfig.Snippet(s.Public.Host, s.Public.Port, ""))
		return 0
	}
	fmt.Fprint(sess, dialSnippet(s.Public, s.clients))
	return 0
}

// dialSnippet is the `--dial` installer: fetch the tunn client (best effort),
// then install the ProxyCommand block. It mirrors the fetch + sha256 logic of
// bootstrapScript, but a download failure only warns — the block's
// missing-binary guard keeps `ssh <relay>+<name>` working.
func dialSnippet(pub Public, clients *clientSet) string {
	var cases strings.Builder
	if clients != nil {
		for _, platform := range clients.platforms {
			sum := clients.byPlatform[platform].sum()
			if sum == "" {
				continue
			}
			fmt.Fprintf(&cases, "  %s) sum=%s ;;\n", shq(platform), sum)
		}
	}
	sshArgs := pub.Host
	if pub.Port != "22" && pub.Port != "" {
		sshArgs = "-p " + pub.Port + " " + pub.Host
	}

	return `#!/bin/sh
# tunn.sh ssh config installer (--dial) — pipe me to sh:  ` + pub.SSH() + ` ssh-config --dial | sh
set -eu
umask 077
# Install the tunn client at $cache/tunn, so the ProxyCommand below can find it.
# Best effort: without it the block's guard falls back to ssh -W.
ssh_cmd=${TUNN_SSH:-ssh}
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
` + cases.String() + `esac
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
    echo "tunn.sh: fetching tunn client ($platform)" >&2
    if $ssh_cmd ` + sshArgs + ` download "$platform" </dev/null > "$tmp" 2>/dev/null; then
      got=$(sha256_of "$tmp")
      if [ -z "$got" ] || [ "$got" = "$sum" ]; then
        chmod 755 "$tmp"; mv -f "$tmp" "$bin"
      else
        echo "tunn.sh: checksum mismatch for tunn client; keeping the relay path" >&2
      fi
    else
      echo "tunn.sh: could not fetch the tunn client; the ssh config falls back to the relay" >&2
    fi
    trap - EXIT
    rm -f "$tmp"
  fi
fi
` + sshconfig.BlockInstaller(pub.Host, sshconfig.DialBlock(pub.Host, pub.Port, ""))
}
