package node

import (
	"os"
	"path/filepath"
)

// installSkill writes the room's agent skill to the shared cross-agent
// location (~/.agents/skills/tunn/SKILL.md) and refreshes per-agent links
// where those agents are installed (M5-D5). The content comes from the
// server in the welcome (M12), so the client no longer embeds it. It is
// idempotent and runs on every connect.
func installSkill(content string) error {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return err
	}
	main := filepath.Join(home, ".agents", "skills", "tunn", "SKILL.md")
	if err := writeFile(main, []byte(content)); err != nil {
		return err
	}
	for _, dir := range []string{
		filepath.Join(home, ".claude", "skills", "tunn"),
		filepath.Join(home, ".config", "opencode", "skills", "tunn"),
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
	return writeFile(filepath.Join(dir, "SKILL.md"), b)
}

// writeFile writes b to path through a temp file so a reader never sees a
// half-written skill.
func writeFile(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
