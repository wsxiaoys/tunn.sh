// Package sshconfig renders the managed ssh config block tunn.sh installs
// (~/.ssh/config): the identity a node pins, and the `Host *.tunn` entry
// that gives every caller the short `ssh <name>.tunn` form. Both the node
// client (via `connect`, which pins the node's identity) and the server
// (which serves the block to any machine with `ssh tunn.sh install | sh`)
// build the same block, so there is one format and one installer. It is the
// ssh-config half of the room's two served installers; internal/skill serves
// the agent skill the same way, with `ssh tunn.sh skill | sh`.
//
// The `Host *.tunn` entry has two modes. The default (what `install`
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
	"runtime"
	"strings"

	"tunn.sh/internal/env"
	"tunn.sh/internal/naming"
)

// The markers delimit the managed block so it can be found, refreshed, and
// removed in place by hand or by a later install.
const (
	BlockStart = "# >>> tunn.sh connect (managed) >>>"
	BlockEnd   = "# <<< tunn.sh connect (managed) <<<"
)

// Block renders the managed block. relay is the ssh host callers reach
// ("tunn.sh"); port and identity are optional: the outer `Host <relay>` entry
// is written only when either is set, and `Host *.tunn` always carries the
// ProxyJump that defines the short form.
func Block(relay, port, identity string) string {
	return block(relay, port, identity, "  ProxyJump "+relay+"\n")
}

// DialBlock is the default (dial) mode: `Host *.tunn` carries a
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
	return DialBlockFor("unix", relay, port, identity, "")
}

// DialBlockFor renders the dial managed block for goos. On Unix it emits the
// sh-guarded ProxyCommand that falls back to `ssh -W` if the binary is absent.
// On Windows it invokes tunn.exe directly with forward slashes and double
// quotes (avoiding PowerShell cold-start latency and working across
// Win32-OpenSSH, PowerShell, VS Code/Cursor Remote-SSH, and Git Bash).
func DialBlockFor(goos, relay, port, identity, binPath string) string {
	if goos == "windows" {
		if binPath == "" {
			binPath = "tunn.exe"
		}
		slashBin := strings.ReplaceAll(binPath, `\`, "/")
		pc := fmt.Sprintf(`"%s" dial --relay %s -- %%h %%p`, slashBin, relay)
		return block(relay, port, identity, "  ProxyCommand "+pc+"\n  ServerAliveInterval 0\n")
	}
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
	b.WriteString("Host *" + naming.TargetSuffix + "\n")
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
		`if [ -x "$b" ]; then exec "$b" dial --relay ` + relay + ` -- "$1" "$2"; ` +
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

// Install atomically installs or updates the managed block in the ssh config at
// path, creating the file (and ~/.ssh directory) if absent. Content is written
// as UTF-8 without BOM using LF line endings. When dialMode is true, binPath is
// used on Windows (defaulting to <CacheDir>/tunn.exe when empty).
func Install(path, relay, port, identity string, dialMode bool, binPath string) (changed bool, err error) {
	if dialMode && runtime.GOOS == "windows" && binPath == "" {
		binPath = filepath.Join(env.CacheDir(), "tunn.exe")
	}
	return installFor(runtime.GOOS, path, relay, port, identity, dialMode, binPath)
}

func installFor(goos, path, relay, port, identity string, dialMode bool, binPath string) (changed bool, err error) {
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	raw := string(b)
	existing := normalizeConfigText(raw)
	var blk string
	if dialMode {
		blk = DialBlockFor(goos, relay, port, identity, binPath)
	} else {
		blk = Block(relay, port, identity)
	}
	next := Replace(existing, blk)
	if err == nil && next == raw {
		return false, nil
	}
	if err := writeAtomic(path, []byte(next)); err != nil {
		return false, err
	}
	return true, nil
}

// Remove deletes the managed block delimited by BlockStart/BlockEnd from path,
// preserving the rest of the file and trimming excess blank lines. It returns
// (false, nil) when the file or managed block does not exist.
func Remove(path string) (removed bool, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	existing := normalizeConfigText(string(b))
	start := strings.Index(existing, BlockStart)
	if start < 0 {
		return false, nil
	}
	end := strings.Index(existing, BlockEnd)
	if end < start {
		return false, nil
	}
	afterEnd := end + len(BlockEnd)
	if afterEnd < len(existing) && existing[afterEnd] == '\n' {
		afterEnd++
	}
	before := strings.TrimRight(existing[:start], "\n")
	after := strings.TrimLeft(existing[afterEnd:], "\n")
	var next string
	switch {
	case before == "" && after == "":
		next = ""
	case before == "":
		next = strings.TrimRight(after, "\n") + "\n"
	case after == "":
		next = before + "\n"
	default:
		next = before + "\n\n" + strings.TrimRight(after, "\n") + "\n"
	}
	if err := writeAtomic(path, []byte(next)); err != nil {
		return false, err
	}
	return true, nil
}

// normalizeConfigText strips a leading UTF-8 BOM and normalizes CRLF to LF so
// managed edits stay clean UTF-8 without BOM and LF endings.
func normalizeConfigText(s string) string {
	s = strings.TrimPrefix(s, "\xef\xbb\xbf")
	return strings.ReplaceAll(s, "\r\n", "\n")
}

// Refresh rewrites the managed block in the ssh config at path with a fresh
// DialBlock (dial is the default mode), replacing the old block in place. It
// preserves any IdentityFile and Port lines found inside the OLD managed
// block, so a dual-role node/caller machine keeps the identity and port a
// `tunn connect` pinned for it. When the managed block is absent it is a
// no-op: (false, nil). The file is written through a unique temp file in the
// same directory and renamed into place (atomic, mode 0600).
func Refresh(path, relay string) (changed bool, err error) {
	binPath := ""
	if runtime.GOOS == "windows" {
		binPath = filepath.Join(env.CacheDir(), "tunn.exe")
	}
	return refreshFor(runtime.GOOS, path, relay, binPath)
}

func refreshFor(goos, path, relay, binPath string) (changed bool, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	raw := string(b)
	existing := normalizeConfigText(raw)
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
	next := Replace(existing, DialBlockFor(goos, relay, port, identity, binPath))
	if next == raw {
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
// install --dial=false | sh`). It is idempotent.
func Snippet(relay, port, identity string) string {
	return InstallScript(relay, Block(relay, port, identity))
}

// InstallScript is the standalone sh program that installs block. A caller that
// needs a preamble first (an optional client download, say) prepends it before
// the BlockInstaller part.
func InstallScript(relay, block string) string {
	return `#!/bin/sh
# tunn.sh ssh config installer — pipe me to sh:  ssh ` + relay + ` install --dial=false | sh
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

// SnippetPS1 is a self-contained PowerShell (5.1 and 7+) program that installs
// the managed ProxyJump block into %USERPROFILE%\.ssh\config as UTF-8 without
// BOM, replacing any prior managed block in place. The body is wrapped in
// `& { ... }` so `$ErrorActionPreference` and local variables stay isolated
// from the caller's interactive session when piped to `Invoke-Expression`.
func SnippetPS1(relay, port, identity string) string {
	return "# tunn.sh ssh config installer (PowerShell) — run:  ssh " + relay + " install --dial=false --ps1 | Out-String | iex\n" +
		"& {\n" +
		"$ErrorActionPreference = 'Stop'\n" +
		BlockInstallerPS1(relay, Block(relay, port, identity)) +
		"}\n"
}

// BlockInstallerPS1 is the PowerShell fragment that atomically replaces the
// managed block in %USERPROFILE%\.ssh\config while preserving everything
// outside BlockStart/BlockEnd, writing UTF-8 without BOM and LF endings.
// Compatible with both Windows PowerShell 5.1 and PowerShell 7+.
func BlockInstallerPS1(relay, block string) string {
	body := strings.TrimRight(block, "\n")
	return `$sshDir = Join-Path $env:USERPROFILE '.ssh'
if (-not (Test-Path -LiteralPath $sshDir)) {
  New-Item -ItemType Directory -Path $sshDir -Force | Out-Null
}
$cfg = Join-Path $sshDir 'config'
$start = ` + psq(BlockStart) + `
$end = ` + psq(BlockEnd) + `
$block = @'
` + body + `
'@
$block = $block -replace "` + "`r`n" + `", "` + "`n" + `"
$kept = New-Object System.Collections.Generic.List[string]
if (Test-Path -LiteralPath $cfg) {
  $raw = [IO.File]::ReadAllText($cfg) -replace "` + "`r`n" + `", "` + "`n" + `"
  $skip = $false
  foreach ($line in ($raw -split "` + "`n" + `")) {
    if ($line.StartsWith($start)) { $skip = $true; continue }
    if ($line.StartsWith($end)) { $skip = $false; continue }
    if (-not $skip) { [void]$kept.Add($line) }
  }
  while ($kept.Count -gt 0 -and $kept[$kept.Count - 1] -eq '') {
    $kept.RemoveAt($kept.Count - 1)
  }
}
if ($kept.Count -gt 0) {
  $out = ($kept -join "` + "`n" + `") + "` + "`n`n" + `" + $block + "` + "`n" + `"
} else {
  $out = $block + "` + "`n" + `"
}
$tmp = "$cfg.tunn.$PID"
try {
  [IO.File]::WriteAllText($tmp, $out, [Text.UTF8Encoding]::new($false))
  Move-Item -LiteralPath $tmp -Destination $cfg -Force
} finally {
  if (Test-Path -LiteralPath $tmp) { Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue }
}
[Console]::Error.WriteLine("tunn.sh: installed the ssh config block in $cfg")
`
}

// psq single-quotes s for PowerShell.
func psq(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
