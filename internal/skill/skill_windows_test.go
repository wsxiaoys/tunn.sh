//go:build windows

package skill

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestInstallCopyFallbackWithConcurrentReaderWindows(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}

	origSymlink := symlinkFn
	symlinkFn = func(string, string) error { return os.ErrPermission }
	t.Cleanup(func() { symlinkFn = origSymlink })

	first := Markdown("hazy-gecko-59", "")
	if err := Install(first); err != nil {
		t.Fatalf("initial Install: %v", err)
	}

	claudeSkill := filepath.Join(home, ".claude", "skills", "tunn", "SKILL.md")
	mainSkill := filepath.Join(home, ".agents", "skills", "tunn", "SKILL.md")

	// Hold both SKILL.md files open for reading without FILE_SHARE_DELETE:
	// repeated Install with unchanged content must skip writes and succeed!
	f1, err := os.Open(mainSkill)
	if err != nil {
		t.Fatal(err)
	}
	f2, err := os.Open(claudeSkill)
	if err != nil {
		_ = f1.Close()
		t.Fatal(err)
	}
	if err := Install(first); err != nil {
		_ = f1.Close()
		_ = f2.Close()
		t.Fatalf("unchanged Install while concurrent readers hold SKILL.md open: %v", err)
	}

	// Now release the readers after 35ms while Install writes changed content:
	// atomicfile.WriteManaged retries and succeeds without os.RemoveAll.
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		time.Sleep(35 * time.Millisecond)
		_ = f1.Close()
		_ = f2.Close()
	}()
	defer func() { <-closed }()

	second := Markdown("calm-badger-42", "")
	if err := Install(second); err != nil {
		t.Fatalf("changed Install over transient open reader: %v", err)
	}
	<-closed

	for _, p := range []string{mainSkill, claudeSkill} {
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != second {
			t.Errorf("%s did not update to calm-badger-42", p)
		}
	}
}

func TestInstallReplacesMismatchedJunctionWindows(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	claudeSkills := filepath.Join(home, ".claude", "skills")
	if err := os.MkdirAll(claudeSkills, 0o755); err != nil {
		t.Fatal(err)
	}
	otherDir := filepath.Join(home, "other-dir")
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}
	otherSentinel := filepath.Join(otherDir, "keep.txt")
	if err := os.WriteFile(otherSentinel, []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}
	junc := filepath.Join(claudeSkills, "tunn")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", junc, otherDir).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J: %v (%s)", err, out)
	}

	want := Markdown("hazy-gecko-59", "")
	if err := Install(want); err != nil {
		t.Fatalf("Install over mismatched junction: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(junc, "SKILL.md"))
	if err != nil {
		t.Fatalf("read SKILL.md after replacing junction: %v", err)
	}
	if string(got) != want {
		t.Errorf("SKILL.md mismatch after replacing junction")
	}
	// Ensure replacing the junction never deleted files inside the old junction target!
	if keep, err := os.ReadFile(otherSentinel); err != nil || string(keep) != "precious" {
		t.Fatalf("old junction target damaged: got %q, err=%v", keep, err)
	}
}
