// Package skill is the agent skill tunn.sh installs: the markdown a coding
// agent reads to reach the machines in a room. Both the server (served over
// `skills@tunn.sh` via SFTP/SCP) and the `tunn` client embed the template,
// so this package is the one source of truth. Connected nodes and caller sync
// render the embedded SKILL.md locally from the validated room ID instead of
// accepting raw markdown from the server. It is the skill counterpart of
// internal/sshconfig.
package skill

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"tunn.sh/internal/atomicfile"
	"tunn.sh/internal/naming"
)

//go:embed SKILL.md
var markdown string

// symlinkFn is os.Symlink, a test seam for forcing copy-fallback mode on Unix.
var symlinkFn = os.Symlink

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

// ValidNode reports whether node is a safe, well-formed tunn node name:
// a non-empty single lowercase ASCII DNS label matching naming.ValidName.
func ValidNode(node string) bool {
	return naming.ValidName(node)
}

// Markdown returns the agent skill for a room. When node is non-empty, the
// rendered frontmatter description and intro identify this machine as node
// (<node>.tunn); when empty, the room-generic skill is returned.
func Markdown(room, node string) string {
	return renderMarkdown(markdown, room, node)
}

func renderMarkdown(tmpl, room, node string) string {
	var descNode, intro string
	if node != "" {
		descNode = "\n  or this node (" + node + ", reachable as " + node + ".tunn)"
		intro = "This machine is node `" + node + "` (`" + node + ".tunn`) in the tunn.sh\n" +
			"room `" + room + "`. The other machines in the room are reachable over the\n" +
			"same `ssh` you already have."
	} else {
		intro = "You are working with the machines in the tunn.sh room `" + room + "`. They are\n" +
			"reachable over the same `ssh` you already have, whether or not the machine\n" +
			"you run on is itself one of the room's nodes."
	}
	return strings.NewReplacer(
		"\r\n", "\n",
		"{{room}}", room,
		"{{desc_node}}", descNode,
		"{{intro}}", intro,
	).Replace(tmpl)
}

// InstallRoom validates room with ValidRoom (and node with ValidNode when
// non-empty) and installs the locally embedded SKILL.md rendered for that room
// and optional local node name. Clients use this so the server never supplies
// raw markdown to be written into the user's coding-agent skill directory.
func InstallRoom(room, node string) error {
	if !ValidRoom(room) {
		return fmt.Errorf("skill: invalid room ID %q", room)
	}
	if node != "" && !ValidNode(node) {
		return fmt.Errorf("skill: invalid node name %q", node)
	}
	return Install(Markdown(room, node))
}

// Install writes the room's agent skill to the shared cross-agent location
// (~/.agents/skills/tunn/SKILL.md) and refreshes per-agent links where those
// agents are installed. Clients should call InstallRoom so the embedded
// SKILL.md is rendered locally from a validated room ID rather than accepting
// raw markdown from the server. Unchanged files are left untouched and changed
// files are replaced atomically via atomicfile.WriteManaged, so concurrent
// readers never see a half-written skill or an os.RemoveAll gap. It is
// idempotent and runs on every connect/sync.
func Install(content string) error {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return err
	}
	want := []byte(content)
	main := filepath.Join(home, ".agents", "skills", "tunn", "SKILL.md")
	if err := writeSkillIfChanged(main, want); err != nil {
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
		if err := linkOrCopy(dir, filepath.Dir(main), want); err != nil {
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
// SKILL.md when symlinks are unavailable. When dir is already a regular
// directory (copy-fallback mode), it updates dir/SKILL.md atomically in place
// without calling os.RemoveAll(dir) or re-attempting os.Symlink.
func linkOrCopy(dir, srcDir string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	rel, err := filepath.Rel(filepath.Dir(dir), srcDir)
	if err != nil {
		rel = srcDir
	}
	if fi, err := os.Lstat(dir); err == nil {
		if isRegularDir(dir, fi) {
			return writeSkillIfChanged(filepath.Join(dir, "SKILL.md"), content)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			if target, rerr := os.Readlink(dir); rerr == nil && target == rel {
				if _, serr := os.Stat(filepath.Join(dir, "SKILL.md")); serr == nil {
					return nil
				}
			}
		}
		// Broken/mismatched symlink, junction, or stray non-directory file.
		// Try os.Remove first so Windows junctions and symlinks are removed
		// cleanly without recursing into their targets.
		if rerr := os.Remove(dir); rerr != nil {
			if rerr := os.RemoveAll(dir); rerr != nil {
				return rerr
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := symlinkFn(rel, dir); err == nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return writeSkillIfChanged(filepath.Join(dir, "SKILL.md"), content)
}

func writeSkillIfChanged(path string, content []byte) error {
	if cur, err := atomicfile.ReadFile(path); err == nil && bytes.Equal(cur, content) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return atomicfile.WriteManaged(path, "SKILL.md.*.tmp", content, 0o644)
}
