// Package sshconfig renders the managed ssh config block tunn.sh installs
// (~/.ssh/config): the identity a node pins, and the `Host <relay>+*` entry
// that gives every caller the short `ssh <relay>+<name>` form. Both the node
// client (via `connect`, which pins the node's identity) and the server
// (which serves the block to any machine with `ssh tunn.sh ssh-config | sh`)
// build the same block, so there is one format and one installer. It is the
// ssh-config half of the room's two served installers; internal/skill serves
// the agent skill the same way, with `ssh tunn.sh skill | sh`.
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
	fmt.Fprintf(&b, "  ProxyJump %s\n", relay)
	if identity != "" {
		fmt.Fprintf(&b, "  IdentityFile %s\n", identity)
	}
	b.WriteString(BlockEnd + "\n")
	return b.String()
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
	block := Block(relay, port, identity)
	return `#!/bin/sh
# tunn.sh ssh config installer — pipe me to sh:  ssh ` + relay + ` ssh-config | sh
set -eu
umask 077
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
