package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tunn.sh/internal/skill"
)

// installSkill writes the room's skill and links it into the agents that are
// actually installed; it must not create a config dir for an absent agent.
func TestInstallSkill(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, dir := range []string{
		filepath.Join(home, ".claude"),
		filepath.Join(home, ".config", "opencode"),
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := installSkill(skill.Markdown("hazy-gecko-59")); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(home, ".agents", "skills", "tunn", "SKILL.md"))
	if err != nil {
		t.Fatalf("main skill: %v", err)
	}
	if !strings.Contains(string(b), "(hazy-gecko-59)") {
		t.Errorf("room not substituted into the skill")
	}
	for _, dir := range []string{
		filepath.Join(home, ".claude", "skills", "tunn"),
		filepath.Join(home, ".config", "opencode", "skills", "tunn"),
	} {
		target, err := os.Readlink(dir)
		if err != nil {
			t.Fatalf("%s is not a symlink: %v", dir, err)
		}
		if !strings.HasPrefix(target, "..") {
			t.Errorf("%s target %q is not relative", dir, target)
		}
		if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err != nil {
			t.Errorf("%s does not resolve to the skill: %v", dir, err)
		}
	}
	// Idempotent.
	if err := installSkill(skill.Markdown("hazy-gecko-59")); err != nil {
		t.Fatal(err)
	}
	// An agent that is not installed gets no link and no directory.
	if err := os.RemoveAll(filepath.Join(home, ".claude")); err != nil {
		t.Fatal(err)
	}
	if err := installSkill(skill.Markdown("hazy-gecko-59")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".claude")); !os.IsNotExist(err) {
		t.Errorf("installSkill recreated an absent agent's dir: %v", err)
	}
}
