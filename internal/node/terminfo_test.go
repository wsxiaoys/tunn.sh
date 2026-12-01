package node

import (
	"os"
	"path/filepath"
	"strings"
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

func TestResolveTermKeepsKnown(t *testing.T) {
	withTerminfo(t, "xterm-ghostty")
	if got := resolveTerm("xterm-ghostty"); got != "xterm-ghostty" {
		t.Errorf("known type rewritten: %q", got)
	}
}

func TestResolveTermFallsBackTo256Color(t *testing.T) {
	withTerminfo(t, "xterm-256color")
	if got := resolveTerm("xterm-ghostty"); got != "xterm-256color" {
		t.Errorf("unknown type = %q, want xterm-256color", got)
	}
}

func TestResolveTermFallsBackToXterm(t *testing.T) {
	withTerminfo(t, "xterm")
	if got := resolveTerm("xterm-ghostty"); got != "xterm" {
		t.Errorf("unknown type with no 256color = %q, want xterm", got)
	}
}

func TestResolveTermPassesThroughDumbAndEmpty(t *testing.T) {
	withTerminfo(t, "xterm-256color")
	if got := resolveTerm("dumb"); got != "dumb" {
		t.Errorf("dumb = %q, want dumb", got)
	}
	if got := resolveTerm(""); got != "" {
		t.Errorf("empty = %q, want empty", got)
	}
}

func TestResolveTermXtermIsLastResort(t *testing.T) {
	withTerminfo(t)
	if got := resolveTerm("wezterm"); got != "xterm" {
		t.Errorf("no entry at all = %q, want xterm", got)
	}
}

// A type whose first byte is not alphanumeric is filed under a hex-named
// subdirectory; the lookup finds it there too.
func TestHasTerminfoHexSubdir(t *testing.T) {
	dir := t.TempDir()
	term := "@weird"
	if err := os.MkdirAll(filepath.Join(dir, "40"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "40", term), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := terminfoDirs
	terminfoDirs = func() []string { return []string{dir} }
	t.Cleanup(func() { terminfoDirs = old })

	if !hasTerminfo(term) {
		t.Errorf("hasTerminfo(%q) = false, want true", term)
	}
}

// The resolved type is what the child's environment carries.
func TestBuildEnvResolvesTerm(t *testing.T) {
	withTerminfo(t, "xterm-256color")
	env := buildEnv(nil, &ptyRequest{Term: "xterm-ghostty"}, "", nil)
	var got string
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == "TERM" {
			got = v
		}
	}
	if got != "xterm-256color" {
		t.Errorf("child TERM = %q, want xterm-256color", got)
	}
}
