// Package skill is the agent skill tunn.sh installs: the markdown a coding
// agent reads to reach the machines in a room. Both the server (for the manual
// `ssh tunn.sh skill | sh` installer) and the `tunn` client embed the template,
// so this package is the one source of truth. Connected nodes and caller sync
// render the embedded SKILL.md locally from the validated room ID instead of
// accepting raw markdown from the server. It is the skill counterpart of
// internal/sshconfig.
package skill

import (
	_ "embed"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

//go:embed SKILL.md
var markdown string

// ValidRoom reports whether room is a safe, well-formed room ID: non-empty,
// at most 64 bytes, containing only ASCII lowercase letters a-z, digits 0-9,
// and '-', and starting and ending with [a-z0-9].
func ValidRoom(room string) bool {
	if len(room) == 0 || len(room) > 64 {
		return false
	}
	isAlnum := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
	}
	if !isAlnum(room[0]) || !isAlnum(room[len(room)-1]) {
		return false
	}
	for i := 0; i < len(room); i++ {
		b := room[i]
		if !isAlnum(b) && b != '-' {
			return false
		}
	}
	return true
}

// Markdown returns the agent skill for a room.
func Markdown(room string) string {
	return strings.ReplaceAll(markdown, "{{room}}", room)
}

// InstallRoom validates room with ValidRoom and installs the locally embedded
// SKILL.md rendered for that room. Clients use this so the server never supplies
// raw markdown to be written into the user's coding-agent skill directory.
func InstallRoom(room string) error {
	if !ValidRoom(room) {
		return fmt.Errorf("skill: invalid room ID %q", room)
	}
	return Install(Markdown(room))
}

// Install writes the room's agent skill to the shared cross-agent location
// (~/.agents/skills/tunn/SKILL.md) and refreshes per-agent links where those
// agents are installed. Clients should call InstallRoom so the embedded
// SKILL.md is rendered locally from a validated room ID rather than accepting
// raw markdown from the server. The main file is written through a unique temp
// file in the target directory and renamed into place, so a reader never sees a
// half-written skill and concurrent installs cannot clash. It is idempotent and
// runs on every connect/sync.
func Install(content string) error {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return err
	}
	main := filepath.Join(home, ".agents", "skills", "tunn", "SKILL.md")
	if err := writeFileAtomic(main, []byte(content), 0o644); err != nil {
		return err
	}
	for _, dir := range []string{
		filepath.Join(home, ".claude", "skills", "tunn"),
	} {
		// Only touch an agent that is actually installed (its config dir
		// exists); otherwise leave the user's home alone.
		if _, err := os.Stat(filepath.Dir(filepath.Dir(dir))); err != nil {
			continue
		}
		if err := linkOrCopy(dir, filepath.Dir(main)); err != nil {
			return err
		}
	}
	return nil
}

// Uninstall removes the installed tunn agent skill from the current user's
// home directory (~/.agents/skills/tunn and ~/.claude/skills/tunn, whether
// symlink or directory). It returns (true, nil) if anything was removed and
// (false, nil) if nothing was present.
func Uninstall() (removed bool, err error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false, err
	}
	return UninstallIn(home)
}

// UninstallIn removes the tunn agent skill from home (~/.agents/skills/tunn
// and ~/.claude/skills/tunn, symlink or directory).
func UninstallIn(home string) (removed bool, err error) {
	if home == "" {
		return false, nil
	}
	paths := []string{
		filepath.Join(home, ".agents", "skills", "tunn"),
		filepath.Join(home, ".claude", "skills", "tunn"),
	}
	for _, p := range paths {
		if _, err := os.Lstat(p); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return removed, err
		}
		if err := os.RemoveAll(p); err != nil {
			return removed, err
		}
		removed = true
	}
	return removed, nil
}

// linkOrCopy makes dir a symlink to srcDir, falling back to a copy of
// srcDir/SKILL.md when symlinks are unavailable.
func linkOrCopy(dir, srcDir string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	rel, err := filepath.Rel(filepath.Dir(dir), srcDir)
	if err != nil {
		rel = srcDir
	}
	if target, err := os.Readlink(dir); err == nil && target == rel {
		return nil
	}
	if _, err := os.Lstat(dir); err == nil {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	if err := os.Symlink(rel, dir); err == nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := os.ReadFile(filepath.Join(srcDir, "SKILL.md"))
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, "SKILL.md"), b, 0o644)
}

// writeFileAtomic writes b to path through a unique temp file in the same
// directory, then renames it into place (atomic), so a reader never sees a
// half-written file and two writers cannot collide on a fixed temp name.
func writeFileAtomic(path string, b []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "SKILL.md.*.tmp")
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
	if err := os.Chmod(tmp, mode); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// snippetDelim ends the heredoc that carries the skill body. It is quoted
// (<<'TUNN_SKILL') so the shell writes the markdown verbatim — no `$` or
// backtick expansion — and it must never appear as a line in SKILL.md.
const snippetDelim = "TUNN_SKILL"

// Snippet is a self-contained POSIX sh program that installs the room's agent
// skill: it writes ~/.agents/skills/tunn/SKILL.md and links it into each
// coding agent that is actually installed (~/.claude),
// preferring a symlink and falling back to a copy — the same rules as the
// node's Go writer (internal/node). It needs no tunn binary: the caller pipes
// it to its own shell (`ssh tunn.sh skill | sh`). It is idempotent.
func Snippet(room string) string {
	return `#!/bin/sh
# tunn.sh agent-skill installer — pipe me to sh:  ssh tunn.sh skill | sh
set -eu
main="$HOME/.agents/skills/tunn"
mkdir -p "$main"
tmp="$main/SKILL.md.tmp.$$"
trap 'rm -f "$tmp"' EXIT
cat > "$tmp" <<'` + snippetDelim + `'
` + Markdown(room) + snippetDelim + `
mv "$tmp" "$main/SKILL.md"
# Link the skill into each coding agent that is actually installed (its config
# dir exists); an absent agent's home is left alone. A symlink keeps the two in
# step; where symlinks are unavailable a copy stands in.
for spec in ".claude:../../.agents/skills/tunn"; do
  agent=${spec%%:*}
  rel=${spec#*:}
  [ -d "$HOME/$agent" ] || continue
  mkdir -p "$HOME/$agent/skills"
  dir="$HOME/$agent/skills/tunn"
  rm -rf "$dir"
  ln -s "$rel" "$dir" 2>/dev/null || { mkdir -p "$dir"; cp "$main/SKILL.md" "$dir/SKILL.md"; }
done
echo "tunn.sh: installed the agent skill in $main" >&2
`
}

// SnippetPS1 is a self-contained PowerShell (5.1 and 7+) program that installs
// the room's agent skill into %USERPROFILE%\.agents\skills\tunn\SKILL.md as
// UTF-8 without BOM and writes a copy into %USERPROFILE%\.claude\skills\tunn\SKILL.md
// when %USERPROFILE%\.claude is a directory. Wrapped in `& { ... }` so local
// variables and `$ErrorActionPreference` never leak into the caller's shell.
// It is idempotent and safe even if `.claude\skills\tunn` is a symlink.
func SnippetPS1(room string) string {
	b64 := base64.StdEncoding.EncodeToString([]byte(Markdown(room)))
	return `# tunn.sh agent-skill installer (PowerShell) — run:  ssh tunn.sh skill --ps1 | Out-String | iex
& {
$ErrorActionPreference = 'Stop'
$main = Join-Path $env:USERPROFILE '.agents\skills\tunn'
if (-not (Test-Path -LiteralPath $main)) {
  New-Item -ItemType Directory -Path $main -Force | Out-Null
}
$bytes = [Convert]::FromBase64String('` + b64 + `')
$dest = Join-Path $main 'SKILL.md'
$tmp = "$dest.tmp.$PID"
try {
  [IO.File]::WriteAllBytes($tmp, $bytes)
  Move-Item -LiteralPath $tmp -Destination $dest -Force
} finally {
  if (Test-Path -LiteralPath $tmp) { Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue }
}
$claudeRoot = Join-Path $env:USERPROFILE '.claude'
if (Test-Path -LiteralPath $claudeRoot -PathType Container) {
  $claudeDir = Join-Path $claudeRoot 'skills\tunn'
  if (-not (Test-Path -LiteralPath $claudeDir)) {
    New-Item -ItemType Directory -Path $claudeDir -Force | Out-Null
  }
  $claudeDest = Join-Path $claudeDir 'SKILL.md'
  $claudeTmp = "$claudeDest.tmp.$PID"
  try {
    [IO.File]::WriteAllBytes($claudeTmp, $bytes)
    Move-Item -LiteralPath $claudeTmp -Destination $claudeDest -Force
  } finally {
    if (Test-Path -LiteralPath $claudeTmp) { Remove-Item -LiteralPath $claudeTmp -Force -ErrorAction SilentlyContinue }
  }
}
[Console]::Error.WriteLine("tunn.sh: installed the agent skill in $main")
}
`
}
