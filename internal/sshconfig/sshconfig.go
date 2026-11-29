// Package sshconfig renders the managed ssh config block tunn.sh installs
// (~/.ssh/config): the identity a node pins, and the `Host <relay>+*` entry
// that gives every caller the short `ssh <relay>+<name>` form. Both the node
// client (via `connect`, which pins the node's identity) and the server
// (which serves the block to any machine with `ssh tunn.sh ssh-config | sh`)
// build the same block, so there is one format and one installer. It is the
// ssh-config half of the room's two served installers; internal/skill serves
// the agent skill the same way, with `ssh tunn.sh skill | sh`.
//
// The `Host <relay>+*` entry has two modes. The default `ProxyJump` needs
// nothing installed and works on any machine; the `--dial` mode writes a
// `ProxyCommand` that runs the tunn client's `dial` agent (LAN direct with a
// relay fallback), degrading to a plain `ssh -W` when that binary is absent,
// for machines that have the client. `tunn connect` installs `--dial` mode,
// because a node already has `$cache/tunn`.
package sshconfig

import (
	"fmt"
	"strings"
)

// The markers delimit the managed block so it can be found, refreshed, and
// removed in place by hand or by a later install.
const (
	BlockStart = "# >>> tunn.sh connect (managed) >>>"
	BlockEnd   = "# <<< tunn.sh connect (managed) <<<"
)

// Block renders the managed block. relay is the ssh host callers reach
// ("tunn.sh"); port and identity are optional: the outer `Host <relay>` entry
// is written only when either is set, and `Host <relay>+*` always carries the
// ProxyJump that defines the short form.
func Block(relay, port, identity string) string {
	return block(relay, port, identity, "  ProxyJump "+relay+"\n")
}

// DialBlock is Block with the `--dial` mode: `Host <relay>+*` carries a
// ProxyCommand that runs the tunn `dial` agent (LAN direct with a relay
// fallback) when `$cache/tunn` is present, and degrades to a plain
// `ssh -W %h:%p <relay>` when it is not — so the block stays safe even on a
// machine that lost the binary.
func DialBlock(relay, port, identity string) string {
	return block(relay, port, identity, "  ProxyCommand "+proxyCommand(relay)+"\n")
}

func block(relay, port, identity, hostLine string) string {
	var b strings.Builder
	b.WriteString(BlockStart + "\n")
	if identity != "" || (port != "" && port != "22") {
		fmt.Fprintf(&b, "Host %s\n", relay)
		if port != "" && port != "22" {
			fmt.Fprintf(&b, "  Port %s\n", port)
		}
		if identity != "" {
			fmt.Fprintf(&b, "  IdentityFile %s\n", identity)
		}
	}
	fmt.Fprintf(&b, "Host %s+*\n", relay)
	b.WriteString(hostLine)
	if identity != "" {
		fmt.Fprintf(&b, "  IdentityFile %s\n", identity)
	}
	b.WriteString(BlockEnd + "\n")
	return b.String()
}

// proxyCommand is the --dial ProxyCommand value. OpenSSH substitutes %h / %p
// and runs it through the user's shell; the inner sh positions them as $1/$2.
// The guard execs the tunn agent when `$cache/tunn` is executable, else falls
// back to `ssh -W` (what ProxyJump does anyway), so a missing binary is never
// worse than the default mode. The relay host is passed explicitly: a
// ProxyCommand inherits no relay context (unlike ProxyJump).
func proxyCommand(relay string) string {
	body := `b="${TUNN_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/tunn.sh}/tunn"; ` +
		`if [ -x "$b" ]; then exec "$b" dial --relay ` + relay + ` "$1" "$2"; ` +
		`else exec ssh -W "$1:$2" ` + relay + `; fi`
	return "sh -c '" + body + "' sh %h %p"
}

// Replace drops any existing managed block from existing and appends block,
// preserving the rest of the file.
func Replace(existing, block string) string {
	if i := strings.Index(existing, BlockStart); i >= 0 {
		if j := strings.Index(existing, BlockEnd); j >= i {
			existing = existing[:i] + existing[j+len(BlockEnd):]
		}
	}
	existing = strings.TrimRight(existing, "\n")
	if existing == "" {
		return block
	}
	return existing + "\n\n" + block
}

// Snippet is a self-contained POSIX sh program that installs the managed
// block into $HOME/.ssh/config, replacing any prior block by its markers. It
// needs no tunn binary: the caller pipes it to its own shell (`ssh tunn.sh
// ssh-config | sh`). It is idempotent.
func Snippet(relay, port, identity string) string {
	return InstallScript(relay, Block(relay, port, identity))
}

// InstallScript is the standalone sh program that installs block. A caller that
// needs a preamble first (an optional client download, say) prepends it before
// the BlockInstaller part.
func InstallScript(relay, block string) string {
	return `#!/bin/sh
# tunn.sh ssh config installer — pipe me to sh:  ssh ` + relay + ` ssh-config | sh
set -eu
` + BlockInstaller(relay, block)
}

// BlockInstaller is the part of the installer after the shebang and `set -eu`:
// it replaces the managed block in $HOME/.ssh/config in place, preserving the
// rest of the file. It assumes block is the rendered managed block text.
func BlockInstaller(relay, block string) string {
	return `umask 077
mkdir -p "$HOME/.ssh"
cfg="$HOME/.ssh/config"
tmp="$cfg.tunn.$$"
trap 'rm -f "$tmp"' EXIT
if [ -f "$cfg" ]; then
  awk -v s=` + shq(BlockStart) + ` -v e=` + shq(BlockEnd) + ` '
    index($0,s)==1 { skip=1; next }
    index($0,e)==1 { skip=0; next }
    skip { next }
    { lines[++n]=$0 }
    END { while (n>0 && lines[n]=="") n--; for (i=1;i<=n;i++) print lines[i] }
  ' "$cfg" > "$tmp"
else
  : > "$tmp"
fi
if [ -s "$tmp" ]; then printf '\n' >> "$tmp"; fi
cat >> "$tmp" <<'TUNN_BLOCK'
` + block + `TUNN_BLOCK
chmod 600 "$tmp"
mv "$tmp" "$cfg"
echo "tunn.sh: installed the ssh config block in $cfg" >&2
`
}

// shq single-quotes s for POSIX sh.
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
