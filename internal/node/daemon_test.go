package node

import "testing"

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
