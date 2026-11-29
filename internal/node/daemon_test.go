package node

import (
	"slices"
	"testing"
)

func TestDaemonArgs(t *testing.T) {
	got := daemonArgs(Config{Server: "tunn.sh"}, "/cache/tunn")
	want := []string{"/cache/tunn", "connect", "--no-daemon", "--server", "tunn.sh"}
	if !slices.Equal(got, want) {
		t.Fatalf("daemonArgs = %v, want %v", got, want)
	}
	gotShell := daemonArgs(Config{Server: "tunn.sh:2222", Shell: "herdr"}, "/cache/tunn")
	wantShell := []string{"/cache/tunn", "connect", "--no-daemon", "--server", "tunn.sh:2222", "--shell", "herdr"}
	if !slices.Equal(gotShell, wantShell) {
		t.Fatalf("daemonArgs with shell = %v, want %v", gotShell, wantShell)
	}
}

func TestSystemdQuote(t *testing.T) {
	for in, want := range map[string]string{
		"herdr":                 `"herdr"`,
		`herdr --session "a b"`: `"herdr --session \"a b\""`,
		"echo $HOME 100%":       `"echo $$HOME 100%%"`,
		"PATH=/usr/bin:/bin":    `"PATH=/usr/bin:/bin"`,
	} {
		if got := systemdQuote(in); got != want {
			t.Errorf("systemdQuote(%q) = %s, want %s", in, got, want)
		}
	}
}
