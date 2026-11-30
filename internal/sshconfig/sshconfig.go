// Package sshconfig renders the managed ssh config block tunn.sh installs
// (~/.ssh/config): the identity a node pins, and the `Host <relay>+*` entry
// that gives every caller the short `ssh <relay>+<name>` form. Both the node
// client (via `connect`, which pins the node's identity) and the server
// (which serves the block to any machine with `ssh tunn.sh ssh-config | sh`)
// build the same block, so there is one format and one installer. It is the
// ssh-config half of the room's two served installers; internal/skill serves
// the agent skill the same way, with `ssh tunn.sh skill | sh`.
//
// The `Host <relay>+*` entry has two modes. The default (what `ssh-config`
// and `tunn connect` install) writes a `ProxyCommand` that runs the tunn
// client's `dial` agent (LAN direct with a relay fallback), degrading to a
// plain `ssh -W` when that binary is absent. The opt-out `--dial=false` mode
// writes a `ProxyJump`, which needs nothing installed and works on any
// machine. `tunn connect` installs the dial mode, because a node already has
// `$cache/tunn`.
package sshconfig

import (
	"fmt"
	"os"
	"path/filepath"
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

// DialBlock is the default (dial) mode: `Host <relay>+*` carries a
// ProxyCommand that runs the tunn `dial` agent (LAN direct with a relay
// fallback) when `$cache/tunn` is present, and degrades to a plain
// `ssh -W %h:%p <relay>` when it is not — so the block stays safe even on a
// machine that lost the binary.
//
// ServerAliveInterval 0 disables OpenSSH's own keepalive: liveness of the
// connection is owned by `tunn dial`, whose resume engine holds the byte
// stream across a transport drop (lid-close, Wi-Fi↔5G roam) and detects a dead
// path with its own heartbeat. Without this, OpenSSH would tear the whole SSH
// session down — and `tunn dial` would exit — the moment a keepalive is not
// answered during a network blip, defeating the resume. The plain ProxyJump
// block (Block) is untouched: it has no resume engine behind it.
func DialBlock(relay, port, identity string) string {
	return block(relay, port, identity, "  ProxyCommand "+proxyCommand(relay)+"\n  ServerAliveInterval 0\n")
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

// proxyCommand is the dial ProxyCommand value. OpenSSH substitutes %h / %p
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

// Refresh rewrites the managed block in the ssh config at path with a fresh
// DialBlock (dial is the default mode), replacing the old block in place. It
// preserves any IdentityFile and Port lines found inside the OLD managed
// block, so a dual-role node+caller machine keeps the identity and port a
// `tunn connect` pinned for it. When the managed block is absent it is a
// no-op: (false, nil). The file is written through a unique temp file in the
// same directory and renamed into place (atomic, mode 0600).
func Refresh(path, relay string) (changed bool, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	existing := string(b)
	start := strings.Index(existing, BlockStart)
	if start < 0 {
		return false, nil
	}
	end := strings.Index(existing, BlockEnd)
	if end < start {
		return false, nil
	}
	oldBlock := existing[start : end+len(BlockEnd)]
	port, identity := blockIdentity(oldBlock)
	next := Replace(existing, DialBlock(relay, port, identity))
	if next == existing {
		return false, nil
	}
	if err := writeAtomic(path, []byte(next)); err != nil {
		return false, err
	}
	return true, nil
}

// blockIdentity extracts the Port and IdentityFile values from a rendered
// managed block, so Refresh can carry them into the new block. Empty when the
// old block pinned neither.
func blockIdentity(block string) (port, identity string) {
	for _, line := range strings.Split(block, "\n") {
		t := strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(t, "Port "); ok && port == "" {
			port = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(t, "IdentityFile "); ok && identity == "" {
			identity = strings.TrimSpace(v)
		}
	}
	return port, identity
}

// writeAtomic writes b to path through a unique temp file in the same
// directory, then renames it into place (atomic). The file is mode 0600, the
// mode an ssh config should have.
func writeAtomic(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "config.*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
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
