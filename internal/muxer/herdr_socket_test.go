package muxer

import (
	"fmt"
	"slices"
	"testing"
)

// TestHerdrSocketEnv pins the one thing a herdr session's environment still
// carries from us: the daemon's own socket, re-exported for the TUI child
// (buildEnv drops every HERDR_* as a nesting marker).
func TestHerdrSocketEnv(t *testing.T) {
	t.Setenv("HERDR_SOCKET_PATH", "/tmp/h.sock")
	want := []string{"HERDR_SOCKET_PATH=/tmp/h.sock"}
	if got := (herdrMuxer{}).ChildEnv(); !slices.Equal(got, want) {
		t.Error(fmt.Sprintf("env = %q, want %q", got, want))
	}
	t.Setenv("HERDR_SOCKET_PATH", "")
	if got := (herdrMuxer{}).ChildEnv(); len(got) != 0 {
		t.Error(fmt.Sprintf("env = %q, want none with no socket to re-export", got))
	}
}
