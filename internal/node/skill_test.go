package node

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// installSkill writes the room's skill and links it into the agents that are
// actually installed; it must not create a config dir for an absent agent.
func TestInstallSkill(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := installSkill("hazy-gecko-59"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(home, ".agents", "skills", "tunn", "SKILL.md"))
	if err != nil {
		t.Fatalf("main skill: %v", err)
	}
	if !strings.Contains(string(b), "(hazy-gecko-59)") {
		t.Errorf("room not substituted into the skill")
	}
	// Only the shared skill and the installed agent's link are created; no
	// other agent's home is touched.
	if got := tunnEntries(t, home); !slices.Equal(got, wantTunn) {
		t.Errorf("skill entries = %v, want %v (shared write + .claude link only)", got, wantTunn)
	}
	link := filepath.Join(home, ".claude", "skills", "tunn")
	if target, err := os.Readlink(link); err != nil {
		if runtime.GOOS != "windows" {
			t.Fatalf("%s is not a symlink: %v", link, err)
		}
	} else if !strings.HasPrefix(target, "..") {
		t.Errorf("%s target %q is not relative", link, target)
	}
	if _, err := os.Stat(filepath.Join(link, "SKILL.md")); err != nil {
		t.Errorf("%s does not resolve to the skill: %v", link, err)
	}
	// Idempotent.
	if err := installSkill("hazy-gecko-59"); err != nil {
		t.Fatal(err)
	}
	// An agent that is not installed gets no link and no directory.
	if err := os.RemoveAll(filepath.Join(home, ".claude")); err != nil {
		t.Fatal(err)
	}
	if err := installSkill("hazy-gecko-59"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".claude")); !os.IsNotExist(err) {
		t.Errorf("installSkill recreated an absent agent's dir: %v", err)
	}
}

// wantTunn is the set of skill entries the installer must create under HOME:
// the shared cross-agent skill and the link for an installed coding agent.
var wantTunn = []string{".agents/skills/tunn", ".claude/skills/tunn"}

// tunnEntries returns every entry (directory or symlink) named "tunn" under
// home, as slash paths relative to home, sorted.
func tunnEntries(t *testing.T, home string) []string {
	t.Helper()
	var got []string
	err := filepath.WalkDir(home, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() != "tunn" {
			return nil
		}
		rel, err := filepath.Rel(home, path)
		if err != nil {
			return err
		}
		got = append(got, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	return got
}
