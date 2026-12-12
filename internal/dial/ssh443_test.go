package dial

import (
	"testing"

	"tunn.sh/internal/prefs"
)

func TestSSH443ModePrefs(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("TUNN_DATA", dataDir)
	t.Setenv("XDG_DATA_HOME", "")

	// Missing prefs.json + env unset -> "auto".
	t.Setenv(dialSSH443Env, "")
	if got := SSH443Mode(); got != "auto" {
		t.Fatalf("missing prefs, env unset = %q, want auto", got)
	}

	// prefs.json ssh_443: false + env unset -> "auto".
	if err := prefs.Save(dataDir, prefs.Default()); err != nil {
		t.Fatal(err)
	}
	if got := SSH443Mode(); got != "auto" {
		t.Fatalf("ssh_443=false, env unset = %q, want auto", got)
	}

	// prefs.json ssh_443: true + env unset -> "always".
	p := prefs.Default()
	p.SSH443 = true
	if err := prefs.Save(dataDir, p); err != nil {
		t.Fatal(err)
	}
	if got := SSH443Mode(); got != "always" {
		t.Fatalf("ssh_443=true, env unset = %q, want always", got)
	}

	// TUNN_SSH_443=off overrides prefs.json ssh_443: true -> "off".
	t.Setenv(dialSSH443Env, "off")
	if got := SSH443Mode(); got != "off" {
		t.Fatalf("ssh_443=true, env=off = %q, want off", got)
	}

	// TUNN_SSH_443=auto overrides prefs.json ssh_443: true -> "auto".
	t.Setenv(dialSSH443Env, "auto")
	if got := SSH443Mode(); got != "auto" {
		t.Fatalf("ssh_443=true, env=auto = %q, want auto", got)
	}
}
