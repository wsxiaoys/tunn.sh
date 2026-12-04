package node

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

// TestHerdrTUIEnvProfile pins the per-client config a herdr TUI child gets: the
// env names a profile file that exists and carries the mouse_capture setting,
// a second call is a no-op, and the daemon's own socket is re-exported.
func TestHerdrTUIEnvProfile(t *testing.T) {
	t.Setenv("HERDR_SOCKET_PATH", "/tmp/h.sock")
	got := herdrTUIEnv()
	var cfg string
	for _, kv := range got {
		if strings.HasPrefix(kv, "HERDR_CONFIG_PATH=") {
			cfg = strings.TrimPrefix(kv, "HERDR_CONFIG_PATH=")
		}
	}
	if cfg == "" {
		t.Fatal(fmt.Sprintf("env = %q, want a config-path pair", got))
	}
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(fmt.Sprintf("profile %s unreadable: %v", cfg, err))
	}
	if string(b) != herdrTUIProfile {
		t.Error(fmt.Sprintf("profile = %q, want %q", b, herdrTUIProfile))
	}
	if !strings.Contains(string(b), "onboarding = false") {
		t.Error("profile leaves herdr's first-run card on")
	}
	if !strings.Contains(string(b), "mouse_capture = false") {
		t.Error("profile leaves herdr's mouse capture on")
	}
	if !strings.HasPrefix(cfg, "/") {
		t.Error(fmt.Sprintf("profile path %s is not absolute", cfg))
	}
	if !slices.Contains(got, "HERDR_SOCKET_PATH=/tmp/h.sock") {
		t.Error(fmt.Sprintf("env = %q, want the socket re-exported", got))
	}
	if again := herdrTUIEnv(); !slices.Equal(again, got) {
		t.Error(fmt.Sprintf("second env = %q, want %q", again, got))
	}
}

// TestHerdrTUIEnvUnwritableState: a state path that is not a directory yields
// no config pair and does not panic — the child then runs on the user's own
// config.
func TestHerdrTUIEnvUnwritableState(t *testing.T) {
	f := strings.Join([]string{t.TempDir(), "not-a-dir"}, "/")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(fmt.Sprintf("seeding: %v", err))
	}
	t.Setenv("TUNN_STATE", f)
	t.Setenv("HERDR_SOCKET_PATH", "")
	for _, kv := range herdrTUIEnv() {
		if strings.HasPrefix(kv, "HERDR_CONFIG_PATH=") {
			t.Error(fmt.Sprintf("env = %q, want no config path", kv))
		}
	}
}
