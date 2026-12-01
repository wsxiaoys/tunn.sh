package node

import (
	"strings"
	"testing"
)

// A child terminal must not inherit tunn.sh's own variables or the markers of
// whatever multiplexer the node daemon happened to be started inside.
func TestBuildEnvDropsNestingMarkers(t *testing.T) {
	withTerminfo(t, "xterm-256color") // keep the terminfo lookup off the host
	for k, v := range map[string]string{
		"KEEP_ME":             "1",
		"TUNN_SSH":            "ssh -i k",
		"HERDR_SOCKET_PATH":   "/tmp/herdr.sock",
		"ZELLIJ":              "1",
		"ZELLIJ_SESSION_NAME": "work",
		"TMUX":                "/tmp/tmux-0/default,1,0",
		"TMUX_PANE":           "%0",
		"STY":                 "1234.pts-0.host",
		"WINDOW":              "0",
		"WINDOWNAME":          "bash",
		"TERM":                "screen-256color",
		"SSH_TTY":             "/dev/pts/7",
	} {
		t.Setenv(k, v)
	}

	env := buildEnv([]string{"LANG=C.UTF-8"}, &ptyRequest{Term: "xterm-256color"}, "")
	// os/exec uses the last value for a duplicate key, so record last-wins.
	effective := map[string]string{}
	counts := map[string]int{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		effective[k] = v
		counts[k]++
	}
	if effective["KEEP_ME"] != "1" {
		t.Fatalf("KEEP_ME dropped: %v", env)
	}
	if effective["LANG"] != "C.UTF-8" {
		t.Fatalf("caller's accepted env did not win: %q", effective["LANG"])
	}
	for _, k := range []string{"TUNN_SSH", "HERDR_SOCKET_PATH", "ZELLIJ", "ZELLIJ_SESSION_NAME",
		"TMUX", "TMUX_PANE", "STY", "WINDOW", "WINDOWNAME", "SSH_TTY"} {
		if counts[k] != 0 {
			t.Errorf("%s leaked into child env", k)
		}
	}
	if effective["TERM"] != "xterm-256color" || counts["TERM"] != 1 {
		t.Errorf("TERM = %q (%d), want xterm-256color once", effective["TERM"], counts["TERM"])
	}
}
