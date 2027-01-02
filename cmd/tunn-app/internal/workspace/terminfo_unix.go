//go:build !windows

package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// defaultTerminfoDirs are ncurses' built-in terminfo directories, searched
// after $TERMINFO, the user's own ~/.terminfo and $TERMINFO_DIRS.
var defaultTerminfoDirs = []string{
	"/etc/terminfo",
	"/lib/terminfo",
	"/usr/share/terminfo",
	"/usr/lib/terminfo",
}

// terminfoDirs lists the directories to search for a compiled entry, in
// ncurses' order: $TERMINFO, then ~/.terminfo, then $TERMINFO_DIRS, then the
// built-in directories. An empty $TERMINFO_DIRS field is the built-in set,
// which is searched last regardless. A test replaces it.
var terminfoDirs = func() []string {
	var dirs []string
	if d := os.Getenv("TERMINFO"); d != "" {
		dirs = append(dirs, d)
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".terminfo"))
	}
	for _, d := range strings.Split(os.Getenv("TERMINFO_DIRS"), ":") {
		if d != "" {
			dirs = append(dirs, d)
		}
	}
	return append(dirs, defaultTerminfoDirs...)
}

// hasTerminfo reports whether the node's terminfo database has a compiled
// entry for term, so a full-screen program run under it (tmux, vim, less) can
// find it. Entries live in a subdirectory named for the type's first byte —
// the character when it is alphanumeric, its hex otherwise.
func hasTerminfo(term string) bool {
	if term == "" {
		return false
	}
	subs := []string{string(term[0]), fmt.Sprintf("%x", term[0])}
	for _, dir := range terminfoDirs() {
		for _, sub := range subs {
			if fi, err := os.Stat(filepath.Join(dir, sub, term)); err == nil && fi.Mode().IsRegular() {
				return true
			}
		}
	}
	return false
}

// resolveTerm maps the caller's terminal type to one the node can actually
// drive, so a login from a terminal whose terminfo the node lacks — Ghostty's
// xterm-ghostty, kitty, wezterm — lands in a working shell instead of dying
// with "missing or unsuitable terminal". An unknown type is replaced by
// xterm-256color, and by plain xterm when even that is missing: the cascade
// the VS Code terminal uses. "dumb" and the empty type pass through — they are
// deliberate requests for a capability-less terminal.
func resolveTerm(term string) string {
	if term == "" || term == "dumb" || hasTerminfo(term) {
		return term
	}
	if hasTerminfo("xterm-256color") {
		return "xterm-256color"
	}
	return "xterm"
}
