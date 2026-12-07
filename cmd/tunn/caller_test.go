package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/sshconfig"
)

// statusEnv points every dir at a fresh temporary tree so tests see a clean
// home, state, cache, and data layout.
func statusEnv(t *testing.T) (home, state string) {
	t.Helper()
	home = t.TempDir()
	state = filepath.Join(home, "state")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("TUNN_STATE", state)
	t.Setenv("TUNN_CACHE", filepath.Join(home, "cache"))
	t.Setenv("TUNN_DATA", filepath.Join(home, "data"))
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	return home, state
}

// waitFor polls cond until it holds or the test times out.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met within 5s")
}

func TestInstallSSHConfigCmd(t *testing.T) {
	home, _ := statusEnv(t)
	cfg := filepath.Join(home, ".ssh", "config")

	// Dial mode (default) with custom relay and port.
	var out, errb strings.Builder
	if code := run([]string{"_install-ssh-config", "--relay", "example.com", "--port", "2222"}, &out, &errb); code != 0 {
		t.Fatalf("_install-ssh-config exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if !strings.Contains(errb.String(), "installed the ssh config block") {
		t.Errorf("stderr = %q, want install confirmation", errb.String())
	}
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	got := string(b)
	for _, want := range []string{
		sshconfig.BlockStart,
		"Host example.com\n",
		"  Port 2222\n",
		"Host *.tunn\n",
		"  ProxyCommand ",
		"  ServerAliveInterval 0\n",
		sshconfig.BlockEnd,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("config missing %q:\n%s", want, got)
		}
	}

	// --dial=false switches to ProxyJump and preserves existing user entries.
	user := "Host mybox\n  HostName 10.0.0.1\n\n"
	if err := os.WriteFile(cfg, []byte(user+got), 0o600); err != nil {
		t.Fatal(err)
	}
	errb.Reset()
	if code := run([]string{"_install-ssh-config", "--relay", "example.com", "--dial=false"}, &out, &errb); code != 0 {
		t.Fatalf("_install-ssh-config --dial=false exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	b, _ = os.ReadFile(cfg)
	got = string(b)
	if !strings.Contains(got, "Host mybox\n  HostName 10.0.0.1\n") || !strings.Contains(got, "  ProxyJump example.com\n") {
		t.Errorf("--dial=false config unexpected:\n%s", got)
	}
	if strings.Contains(got, "ProxyCommand") {
		t.Errorf("--dial=false left ProxyCommand behind:\n%s", got)
	}

	// Extra positional arg returns usage error.
	errb.Reset()
	if code := run([]string{"_install-ssh-config", "extra"}, &out, &errb); code != exitUsage {
		t.Errorf("extra arg exit = %d, want %d", code, exitUsage)
	}
}
