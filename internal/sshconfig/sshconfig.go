// Package sshconfig renders the managed ssh config tunn.sh installs: a
// standalone file (`~/.ssh/config.d/tunn.conf`) included from the top of
// `~/.ssh/config` via `Include config.d/tunn.conf`. It holds the identity a
// node pins and the `Host *.tunn` entry that gives every caller the short
// `ssh <name>.tunn` form. Both the node client (via `connect`, which pins the
// node's identity) and the server (which serves the installer to any machine
// with `ssh tunn.sh install | sh`) write the same layout, migrating any legacy
// inline block out of `~/.ssh/config`. For the agent skill, internal/skill
// embeds the template served over `skills@tunn.sh` via SFTP/SCP
// (`mkdir -p ~/.agents/skills && scp -r skills@tunn.sh:tunn ~/.agents/skills/`).
//
// The `Host *.tunn` entry has two modes. The default (what `install`
// and `tunn connect` install) writes a `ProxyCommand` that runs the tunn
// client's `dial` agent (LAN direct with a relay fallback). The opt-out
// `--dial=false` mode writes a `ProxyJump`, which needs nothing installed and
// works on any machine. `tunn connect` installs the dial mode, because a node
// already has `~/.local/bin/tunn`.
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

// The markers delimit the managed block inside the included config file (and
// legacy inline blocks written into ~/.ssh/config before the Include switch).
const (
	BlockStart = "# >>> tunn.sh connect (managed) >>>"
	BlockEnd   = "# <<< tunn.sh connect (managed) <<<"

	// IncludeRel is the relative path inside ~/.ssh/ that holds tunn.sh's
	// managed ssh config. OpenSSH resolves relative Include paths against
	// ~/.ssh/ on both Unix and Windows, avoiding spaces in user home paths.
	IncludeRel = "config.d/tunn.conf"

	// IncludeLine is the directive prepended to ~/.ssh/config. Placing it
	// before any Host/Match block keeps it unconditional per ssh_config(5).
	IncludeLine = "Include " + IncludeRel
)

// IncludePath returns the absolute path to the managed include file paired
// with the ssh config at configPath (e.g. ~/.ssh/config -> ~/.ssh/config.d/tunn.conf).
func IncludePath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), filepath.FromSlash(IncludeRel))
}

// Block renders the managed block. relay is the ssh host callers reach
// ("tunn.sh"); port and identity are optional: the outer `Host <relay>` entry
// is written only when either is set, and `Host *.tunn` always carries the
// ProxyJump that defines the short form.
func Block(relay, port, identity string) string {
	return block(relay, port, identity, "", "  ProxyJump "+relay+"\n")
}

// DialBlock is the default (dial) mode: `Host *.tunn` carries a
// ProxyCommand that invokes the tunn `dial` agent directly (LAN direct with a
// relay fallback), and on default-port relays `Host <relay>` carries the same
// ProxyCommand so `ssh <relay>` gets automatic :22 → :443 fallback without
// disabling OpenSSH keepalives on the relay itself.
//
// ServerAliveInterval 0 disables OpenSSH's own keepalive on `Host *.tunn`:
// liveness of the connection is owned by `tunn dial`, whose resume engine holds
// the byte stream across a transport drop (lid-close, Wi-Fi↔5G roam) and
// detects a dead path with its own heartbeat. Without this, OpenSSH would tear
// the whole SSH session down — and `tunn dial` would exit — the moment a
// keepalive is not answered during a network blip, defeating the resume. The
// plain ProxyJump block (Block) is untouched: it has no resume engine behind it.
func DialBlock(relay, port, identity string) string {
	return DialBlockFor("unix", relay, port, identity, "")
}

// DialBlockFor renders the dial managed block for goos. On Unix it invokes
// `~/.local/bin/tunn dial` directly. On Windows it invokes tunn.exe directly
// with forward slashes and double quotes (avoiding PowerShell cold-start
// latency and working across Win32-OpenSSH, PowerShell, VS Code/Cursor
// Remote-SSH, and Git Bash).
func DialBlockFor(goos, relay, port, identity, binPath string) string {
	var pc string
	if goos == "windows" {
		if binPath == "" {
			binPath = "tunn.exe"
		}
		slashBin := strings.ReplaceAll(binPath, `\`, "/")
		pc = fmt.Sprintf(`"%s" %s`, slashBin, dialArgs(relay))
	} else {
		pc = proxyCommand(relay)
	}
	relayLine := ""
	if relay != "" && (port == "" || port == "22") {
		relayLine = "  ProxyCommand " + pc + "\n"
	}
	return block(relay, port, identity, relayLine, "  ProxyCommand "+pc+"\n  ServerAliveInterval 0\n")
}

func block(relay, port, identity, relayLine, hostLine string) string {
	var b strings.Builder
	b.WriteString(BlockStart + "\n")
	if relayLine != "" || identity != "" || (port != "" && port != "22") {
		fmt.Fprintf(&b, "Host %s\n", relay)
		if port != "" && port != "22" {
			fmt.Fprintf(&b, "  Port %s\n", port)
		}
		if relayLine != "" {
			b.WriteString(relayLine)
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

// proxyCommand is the Unix dial ProxyCommand value. OpenSSH substitutes %h / %p
// and expands ~ via the user's shell. The relay flag is omitted for the default
// relay ("tunn.sh") since `tunn dial` defaults to it.
func proxyCommand(relay string) string {
	return "~/.local/bin/tunn " + dialArgs(relay)
}

func dialArgs(relay string) string {
	if relay == "" || relay == "tunn.sh" {
		return "dial -- %h %p"
	}
	return fmt.Sprintf("dial --relay %s -- %%h %%p", relay)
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

// EnsureInclude strips any legacy inline managed block from existing and
// prepends IncludeLine at the top of the file if not already present (leaving
// an existing IncludeLine in its current position so user overrides placed
// above it are preserved).
func EnsureInclude(existing string) string {
	existing = normalizeConfigText(existing)
	for {
		next, stripped := stripBlock(existing)
		if !stripped {
			break
		}
		existing = next
	}
	if hasIncludeLine(existing) {
		return existing
	}
	trimmed := strings.TrimLeft(existing, "\n")
	if trimmed == "" {
		return IncludeLine + "\n"
	}
	return IncludeLine + "\n\n" + strings.TrimRight(trimmed, "\n") + "\n"
}

func hasIncludeLine(s string) bool {
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) == IncludeLine {
			return true
		}
	}
	return false
}

// Install atomically installs or updates the managed ssh config at
// IncludePath(path) (~/.ssh/config.d/tunn.conf) and ensures path
// (~/.ssh/config) includes it via IncludeLine, migrating any legacy inline
// managed block. Content is written as UTF-8 without BOM using LF line
// endings. When dialMode is true, binPath is used on Windows (defaulting to
// <CacheDir>/tunn.exe when empty).
func Install(path, relay, port, identity string, dialMode bool, binPath string) (changed bool, err error) {
	if dialMode && runtime.GOOS == "windows" && binPath == "" {
		binPath = filepath.Join(env.CacheDir(), "tunn.exe")
	}
	return installFor(runtime.GOOS, path, relay, port, identity, dialMode, binPath)
}

func installFor(goos, path, relay, port, identity string, dialMode bool, binPath string) (changed bool, err error) {
	var blk string
	if dialMode {
		blk = DialBlockFor(goos, relay, port, identity, binPath)
	} else {
		blk = Block(relay, port, identity)
	}

	incPath := IncludePath(path)
	incBytes, incErr := os.ReadFile(incPath)
	if incErr != nil && !os.IsNotExist(incErr) {
		return false, incErr
	}
	incChanged := incErr != nil || string(incBytes) != blk
	if incChanged {
		if err := writeAtomic(incPath, []byte(blk)); err != nil {
			return false, err
		}
	}

	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	raw := string(b)
	next := EnsureInclude(raw)
	cfgChanged := err != nil || next != raw
	if cfgChanged {
		if err := writeAtomic(path, []byte(next)); err != nil {
			return false, err
		}
	}
	return incChanged || cfgChanged, nil
}

// Remove deletes the managed include file paired with path and strips both
// IncludeLine and any legacy inline managed block from path, preserving the
// rest of the file and trimming excess blank lines. It returns (false, nil)
// when nothing managed exists.
func Remove(path string) (removed bool, err error) {
	incPath := IncludePath(path)
	if err := os.Remove(incPath); err == nil {
		removed = true
	} else if !os.IsNotExist(err) {
		return false, err
	}

	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return removed, nil
		}
		return false, err
	}
	existing := normalizeConfigText(string(b))
	next, strippedBlock := stripAllBlocks(existing)
	next, strippedInc := stripIncludeLines(next)
	if !strippedBlock && !strippedInc {
		return removed, nil
	}
	if err := writeAtomic(path, []byte(next)); err != nil {
		return false, err
	}
	return true, nil
}

func stripAllBlocks(existing string) (string, bool) {
	removed := false
	for {
		next, ok := stripBlock(existing)
		if !ok {
			return existing, removed
		}
		existing = next
		removed = true
	}
}

func stripBlock(existing string) (string, bool) {
	start := strings.Index(existing, BlockStart)
	if start < 0 {
		return existing, false
	}
	end := strings.Index(existing, BlockEnd)
	if end < start {
		return existing, false
	}
	afterEnd := end + len(BlockEnd)
	if afterEnd < len(existing) && existing[afterEnd] == '\n' {
		afterEnd++
	}
	before := strings.TrimRight(existing[:start], "\n")
	after := strings.TrimLeft(existing[afterEnd:], "\n")
	return joinAroundRemoval(before, after), true
}

func stripIncludeLines(existing string) (string, bool) {
	removed := false
	for {
		lines := strings.Split(existing, "\n")
		idx := -1
		for i, line := range lines {
			if strings.TrimSpace(line) == IncludeLine {
				idx = i
				break
			}
		}
		if idx < 0 {
			return existing, removed
		}
		removed = true
		before := strings.TrimRight(strings.Join(lines[:idx], "\n"), "\n")
		after := strings.TrimLeft(strings.Join(lines[idx+1:], "\n"), "\n")
		existing = joinAroundRemoval(before, after)
	}
}

func joinAroundRemoval(before, after string) string {
	switch {
	case before == "" && after == "":
		return ""
	case before == "":
		return strings.TrimRight(after, "\n") + "\n"
	case after == "":
		return before + "\n"
	default:
		return before + "\n\n" + strings.TrimRight(after, "\n") + "\n"
	}
}

// normalizeConfigText strips a leading UTF-8 BOM and normalizes CRLF to LF so
// managed edits stay clean UTF-8 without BOM and LF endings.
func normalizeConfigText(s string) string {
	s = strings.TrimPrefix(s, "\xef\xbb\xbf")
	return strings.ReplaceAll(s, "\r\n", "\n")
}

// Refresh rewrites the managed ssh config with a fresh DialBlock (dial is the
// default mode). When IncludePath(path) exists it refreshes that file in place
// and ensures path includes it; when only a legacy inline managed block exists
// in path it migrates it to IncludePath(path) + IncludeLine. Any IdentityFile
// and Port pinned in the previous managed block are preserved. When neither is
// present it is a no-op: (false, nil).
func Refresh(path, relay string) (changed bool, err error) {
	binPath := ""
	if runtime.GOOS == "windows" {
		binPath = filepath.Join(env.CacheDir(), "tunn.exe")
	}
	return refreshFor(runtime.GOOS, path, relay, binPath)
}

func refreshFor(goos, path, relay, binPath string) (changed bool, err error) {
	incPath := IncludePath(path)
	incBytes, incErr := os.ReadFile(incPath)
	if incErr != nil && !os.IsNotExist(incErr) {
		return false, incErr
	}
	hasIncFile := incErr == nil

	cfgBytes, cfgErr := os.ReadFile(path)
	if cfgErr != nil && !os.IsNotExist(cfgErr) {
		return false, cfgErr
	}
	rawCfg := string(cfgBytes)
	existingCfg := normalizeConfigText(rawCfg)

	var oldBlock string
	if hasIncFile {
		oldBlock = normalizeConfigText(string(incBytes))
	} else {
		start := strings.Index(existingCfg, BlockStart)
		if start < 0 {
			return false, nil
		}
		end := strings.Index(existingCfg, BlockEnd)
		if end < start {
			return false, nil
		}
		oldBlock = existingCfg[start : end+len(BlockEnd)]
	}

	port, identity := blockIdentity(oldBlock)
	blk := DialBlockFor(goos, relay, port, identity, binPath)

	incChanged := !hasIncFile || string(incBytes) != blk
	if incChanged {
		if err := writeAtomic(incPath, []byte(blk)); err != nil {
			return false, err
		}
	}

	nextCfg := EnsureInclude(rawCfg)
	cfgChanged := cfgErr != nil || nextCfg != rawCfg
	if cfgChanged {
		if err := writeAtomic(path, []byte(nextCfg)); err != nil {
			return false, err
		}
	}
	return incChanged || cfgChanged, nil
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
// it writes the managed config to $HOME/.ssh/config.d/tunn.conf and ensures
// $HOME/.ssh/config includes it at the top, stripping any legacy inline block
// while preserving the rest of the file.
func BlockInstaller(relay, block string) string {
	return `umask 077
mkdir -p "$HOME/.ssh/config.d"
inc="$HOME/.ssh/` + IncludeRel + `"
inc_tmp="$inc.tunn.$$"
cfg="$HOME/.ssh/config"
tmp="$cfg.tunn.$$"
trap 'rm -f "$inc_tmp" "$tmp"' EXIT
cat > "$inc_tmp" <<'TUNN_BLOCK'
` + block + `TUNN_BLOCK
chmod 600 "$inc_tmp"
mv "$inc_tmp" "$inc"
if [ -f "$cfg" ]; then
  awk -v s=` + shq(BlockStart) + ` -v e=` + shq(BlockEnd) + ` -v inc=` + shq(IncludeLine) + ` '
    index($0,s)==1 { skip=1; next }
    index($0,e)==1 { skip=0; next }
    skip { next }
    {
      trimmed=$0; sub(/^[ \t]+/, "", trimmed); sub(/[ \t]+$/, "", trimmed)
      if (trimmed == inc) has_inc=1
      lines[++n]=$0
    }
    END {
      while (n>0 && lines[n]=="") n--
      first=1
      while (first<=n && lines[first]=="") first++
      if (!has_inc) {
        print inc
        if (first<=n) print ""
      }
      for (i=first;i<=n;i++) print lines[i]
    }
  ' "$cfg" > "$tmp"
else
  printf '%s\n' ` + shq(IncludeLine) + ` > "$tmp"
fi
chmod 600 "$tmp"
mv "$tmp" "$cfg"
echo "tunn.sh: installed ssh config in $inc (included from $cfg)" >&2
`
}

// shq single-quotes s for POSIX sh.
func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// SnippetPS1 is a self-contained PowerShell (5.1 and 7+) program that installs
// the managed ProxyJump config into %USERPROFILE%\.ssh\config.d\tunn.conf and
// includes it from %USERPROFILE%\.ssh\config as UTF-8 without BOM. The body is
// wrapped in `& { ... }` so `$ErrorActionPreference` and local variables stay
// isolated from the caller's interactive session when piped to
// `Invoke-Expression`.
func SnippetPS1(relay, port, identity string) string {
	return "# tunn.sh ssh config installer (PowerShell) — run:  ssh " + relay + " install --dial=false --ps1 | Out-String | iex\n" +
		"& {\n" +
		"$ErrorActionPreference = 'Stop'\n" +
		BlockInstallerPS1(relay, Block(relay, port, identity)) +
		"}\n"
}

// BlockInstallerPS1 is the PowerShell fragment that atomically writes the
// managed block to %USERPROFILE%\.ssh\config.d\tunn.conf and ensures
// %USERPROFILE%\.ssh\config includes it at the top (stripping any legacy
// inline block), writing UTF-8 without BOM and LF endings. Compatible with
// both Windows PowerShell 5.1 and PowerShell 7+.
func BlockInstallerPS1(relay, block string) string {
	body := strings.TrimRight(block, "\n")
	return `$sshDir = Join-Path $env:USERPROFILE '.ssh'
$incDir = Join-Path $sshDir 'config.d'
if (-not (Test-Path -LiteralPath $incDir)) {
  New-Item -ItemType Directory -Path $incDir -Force | Out-Null
}
$inc = Join-Path $incDir 'tunn.conf'
$cfg = Join-Path $sshDir 'config'
$start = ` + psq(BlockStart) + `
$end = ` + psq(BlockEnd) + `
$incLine = ` + psq(IncludeLine) + `
$block = @'
` + body + `
'@
$block = ($block -replace "` + "`r`n" + `", "` + "`n" + `") + "` + "`n" + `"
$incTmp = "$inc.tunn.$PID"
try {
  [IO.File]::WriteAllText($incTmp, $block, [Text.UTF8Encoding]::new($false))
  Move-Item -LiteralPath $incTmp -Destination $inc -Force
} finally {
  if (Test-Path -LiteralPath $incTmp) { Remove-Item -LiteralPath $incTmp -Force -ErrorAction SilentlyContinue }
}
$kept = New-Object System.Collections.Generic.List[string]
$hasInc = $false
if (Test-Path -LiteralPath $cfg) {
  $raw = [IO.File]::ReadAllText($cfg) -replace "` + "`r`n" + `", "` + "`n" + `"
  $skip = $false
  foreach ($line in ($raw -split "` + "`n" + `")) {
    if ($line.StartsWith($start)) { $skip = $true; continue }
    if ($line.StartsWith($end)) { $skip = $false; continue }
    if (-not $skip) {
      if ($line.Trim() -eq $incLine) { $hasInc = $true }
      [void]$kept.Add($line)
    }
  }
  while ($kept.Count -gt 0 -and $kept[$kept.Count - 1] -eq '') {
    $kept.RemoveAt($kept.Count - 1)
  }
  while ($kept.Count -gt 0 -and $kept[0] -eq '') {
    $kept.RemoveAt(0)
  }
}
if ($hasInc) {
  $out = ($kept -join "` + "`n" + `") + "` + "`n" + `"
} elseif ($kept.Count -gt 0) {
  $out = $incLine + "` + "`n`n" + `" + ($kept -join "` + "`n" + `") + "` + "`n" + `"
} else {
  $out = $incLine + "` + "`n" + `"
}
$tmp = "$cfg.tunn.$PID"
try {
  [IO.File]::WriteAllText($tmp, $out, [Text.UTF8Encoding]::new($false))
  Move-Item -LiteralPath $tmp -Destination $cfg -Force
} finally {
  if (Test-Path -LiteralPath $tmp) { Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue }
}
[Console]::Error.WriteLine("tunn.sh: installed ssh config in $inc (included from $cfg)")
`
}

// psq single-quotes s for PowerShell.
func psq(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
