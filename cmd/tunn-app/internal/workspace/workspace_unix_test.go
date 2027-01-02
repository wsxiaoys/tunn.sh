//go:build unix

package workspace

import (
	"strings"
	"testing"
)

func TestBuildShellEnvDropsNestingMarkers(t *testing.T) {
	for k, v := range map[string]string{
		"KEEP_ME":             "1",
		"TUNN_SSH":            "ssh -i k",
		"HERDR_SOCKET_PATH":   "/tmp/herdr.sock",
		"ZELLIJ":              "1",
		"ZELLIJ_SESSION_NAME": "work",
		"TMUX":                "/tmp/tmux-1000/default,123,0",
		"HC_TERMINAL_ID":      "t1",
		"REX_BLOCK":           "b1",
		"TERM":                "screen-256color",
		"SSH_TTY":             "/dev/pts/7",
		"SSH_AUTH_SOCK":       "/node/own/agent.sock",
	} {
		t.Setenv(k, v)
	}

	env := buildShellEnv(
		[]string{"LANG=C.UTF-8", "SSH_AUTH_SOCK=/forwarded/agent.sock"},
		"xterm-256color",
		"10.0.0.1 54321 22",
		"10.0.0.1 54321 10.0.0.2 22",
	)
	effective := map[string]string{}
	counts := map[string]int{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		effective[k] = v
		counts[k]++
	}
	if effective["KEEP_ME"] != "1" {
		t.Fatalf("KEEP_ME dropped")
	}
	if effective["LANG"] != "C.UTF-8" {
		t.Fatalf("LANG = %q, want C.UTF-8", effective["LANG"])
	}
	if effective["SSH_AUTH_SOCK"] != "/forwarded/agent.sock" || counts["SSH_AUTH_SOCK"] != 1 {
		t.Fatalf("SSH_AUTH_SOCK = %q (%d), want /forwarded/agent.sock once", effective["SSH_AUTH_SOCK"], counts["SSH_AUTH_SOCK"])
	}
	if effective["SSH_CLIENT"] != "10.0.0.1 54321 22" || effective["SSH_CONNECTION"] != "10.0.0.1 54321 10.0.0.2 22" {
		t.Fatalf("SSH_CLIENT/SSH_CONNECTION = %q / %q", effective["SSH_CLIENT"], effective["SSH_CONNECTION"])
	}
	for _, k := range []string{"TUNN_SSH", "HERDR_SOCKET_PATH", "ZELLIJ", "ZELLIJ_SESSION_NAME", "TMUX", "HC_TERMINAL_ID", "REX_BLOCK", "SSH_TTY"} {
		if counts[k] != 0 {
			t.Errorf("%s leaked into muxer child env", k)
		}
	}
}
