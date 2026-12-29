//go:build !windows

package node

import (
	"os"
	"path/filepath"
	"testing"
)

// withTerminfo points the terminfo lookup at one directory for a test,
// holding an entry for each named type (in the subdirectory its first byte
// names). It keeps the test independent of the host's terminfo database.
func withTerminfo(t *testing.T, terms ...string) {
	t.Helper()
	dir := t.TempDir()
	for _, term := range terms {
		sub := filepath.Join(dir, string(term[0]))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, term), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := terminfoDirs
	terminfoDirs = func() []string { return []string{dir} }
	t.Cleanup(func() { terminfoDirs = old })
}

func TestResolveTerm(t *testing.T) {
	cases := []struct {
		name  string
		avail []string
		in    string
		want  string
	}{
		{"keeps_known", []string{"xterm-ghostty"}, "xterm-ghostty", "xterm-ghostty"},
		{"falls_back_to_256color", []string{"xterm-256color"}, "xterm-ghostty", "xterm-256color"},
		{"falls_back_to_xterm", []string{"xterm"}, "xterm-ghostty", "xterm"},
		{"passes_through_dumb", []string{"xterm-256color"}, "dumb", "dumb"},
		{"passes_through_empty", []string{"xterm-256color"}, "", ""},
		{"xterm_last_resort", nil, "wezterm", "xterm"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withTerminfo(t, tc.avail...)
			if got := resolveTerm(tc.in); got != tc.want {
				t.Errorf("resolveTerm(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// A type whose first byte is not alphanumeric is filed under a hex-named
// subdirectory; the lookup finds it there too.
func TestHasTerminfoHexSubdir(t *testing.T) {
	dir := t.TempDir()
	term := "@weird"
	seedFile(t, filepath.Join(dir, "40", term), "x")
	old := terminfoDirs
	terminfoDirs = func() []string { return []string{dir} }
	t.Cleanup(func() { terminfoDirs = old })
	if !hasTerminfo(term) {
		t.Errorf("hasTerminfo(%q) = false, want true", term)
	}
}
