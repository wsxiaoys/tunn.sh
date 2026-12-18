// Package skill is the agent skill tunn.sh installs: the markdown a coding
// agent reads to reach the machines in a room. Both the server (served over
// `skills@tunn.sh` via SFTP/SCP) and the `tunn` client embed the template,
// so this package is the one source of truth. Connected nodes and caller sync
// render the embedded SKILL.md locally from the validated room ID instead of
// accepting raw markdown from the server. It is the skill counterpart of
// internal/sshconfig.
package skill

import (
	_ "embed"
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
