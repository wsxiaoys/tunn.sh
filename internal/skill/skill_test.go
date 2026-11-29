package skill

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestMarkdown(t *testing.T) {
	md := Markdown("hazy-gecko-59")
	for _, want := range []string{
		"name: tunn",
		"managed-by: tunn.sh",
		"(hazy-gecko-59)",
		"ssh tunn.sh info",
		"ssh tunn.sh+<name> '<cmd>'",
		"scp ./file tunn.sh+<name>:~/work/",
		"ssh -N -L <port>:127.0.0.1:<port> tunn.sh+<name>",
		"ssh tunn.sh ssh-config | sh",
		"ssh tunn.sh skill | sh",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("skill missing %q", want)
		}
	}
	if strings.Contains(md, "{{room}}") {
		t.Error("room placeholder left in the skill")
	}
	// The documented target is the short form only: neither the -J form nor
	// its node+ prefix appears anywhere in the skill.
	for _, banned := range []string{"node+", "-J"} {
		if strings.Contains(md, banned) {
			t.Errorf("skill must not mention %q", banned)
		}
	}
}

// Snippet installs the room's skill and links it into the agents that are
// present, leaving an absent agent's home alone — the sh half of the node's
// Go writer (internal/node).
func TestSnippet(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func() string {
		out, err := exec.Command("sh", "-c", Snippet("hazy-gecko-59")).CombinedOutput()
		if err != nil {
			t.Fatalf("snippet: %v\n%s", err, out)
		}
		return string(out)
	}
	out := run()
	if !strings.Contains(out, "installed the agent skill") {
		t.Errorf("snippet did not report success:\n%s", out)
	}
	b, err := os.ReadFile(filepath.Join(home, ".agents", "skills", "tunn", "SKILL.md"))
	if err != nil {
		t.Fatalf("main skill: %v", err)
	}
	if !strings.Contains(string(b), "(hazy-gecko-59)") {
		t.Errorf("room not substituted into the skill")
	}
	link := filepath.Join(home, ".claude", "skills", "tunn")
	target, err := os.Readlink(link)
	if err != nil {
		t.Fatalf("%s is not a symlink: %v", link, err)
	}
	if !strings.HasPrefix(target, "..") {
		t.Errorf("%s target %q is not relative", link, target)
	}
	if _, err := os.Stat(filepath.Join(link, "SKILL.md")); err != nil {
		t.Errorf("%s does not resolve to the skill: %v", link, err)
	}
	// An agent that is not installed gets no link and no directory.
	if _, err := os.Lstat(filepath.Join(home, ".config", "opencode")); !os.IsNotExist(err) {
		t.Errorf("snippet created an absent agent's dir: %v", err)
	}
	// Idempotent.
	run()
}

// Install writes the main file atomically (no leftover temp files), links
// only the agents that are present, and is idempotent.
func TestInstall(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Install(Markdown("hazy-gecko-59")); err != nil {
		t.Fatal(err)
	}
	mainDir := filepath.Join(home, ".agents", "skills", "tunn")
	b, err := os.ReadFile(filepath.Join(mainDir, "SKILL.md"))
	if err != nil {
		t.Fatalf("main skill: %v", err)
	}
	if !strings.Contains(string(b), "(hazy-gecko-59)") {
		t.Errorf("room not substituted into the skill")
	}
	// Only the present agent is linked; the absent one keeps no directory.
	link := filepath.Join(home, ".claude", "skills", "tunn")
	if target, err := os.Readlink(link); err != nil {
		t.Fatalf("%s is not a symlink: %v", link, err)
	} else if !strings.HasPrefix(target, "..") {
		t.Errorf("%s target %q is not relative", link, target)
	}
	if _, err := os.Lstat(filepath.Join(home, ".config", "opencode")); !os.IsNotExist(err) {
		t.Errorf("Install created an absent agent's dir: %v", err)
	}
	// No leftover temp file from the atomic write.
	entries, err := os.ReadDir(mainDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("leftover temp file: %s", e.Name())
		}
	}
	// Idempotent.
	if err := Install(Markdown("hazy-gecko-59")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Readlink(link); err != nil {
		t.Errorf("link dropped after a second install: %v", err)
	}
}
