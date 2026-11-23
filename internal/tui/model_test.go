package tui

import (
	"strings"
	"testing"

	"tunn.sh/internal/registry"
)

// TestViewUsesLFOnly guards a subtle rendering bug: Bubble Tea splits the
// model's View on "\n" and then appends an erase-to-end-of-line escape. If a
// line ends in "\r", the cursor returns to column 0 *before* the erase runs, so
// the renderer wipes the line it just drew — leaving a blank screen on a real
// terminal (tmux or not). View() must therefore use bare "\n".
func TestViewUsesLFOnly(t *testing.T) {
	reg := registry.New(registry.Config{
		DownBytesPerSec: 2048,
		UpBytesPerSec:   1024,
		MaxConns:        1,
	})
	if _, ok := reg.Acquire("SHA256:test"); !ok {
		t.Fatal("Acquire failed")
	}

	m := Model{reg: reg, key: "SHA256:test"}
	v := m.View()

	if strings.ContainsRune(v, '\r') {
		t.Fatalf("View() contains a carriage return; Bubble Tea will erase each line.\nView:\n%q", v)
	}
	for _, want := range []string{"tunn.sh", "download cap", "upload cap", "max conns", "forwarding", "keys:"} {
		if !strings.Contains(v, want) {
			t.Errorf("View() missing %q:\n%s", want, v)
		}
	}
}
