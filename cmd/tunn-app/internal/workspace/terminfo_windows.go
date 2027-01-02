//go:build windows

package workspace

// resolveTerm normalizes the caller's terminal type for Windows ConPTY.
// Windows does not use /usr/share/terminfo, so looking up compiled terminfo
// entries would unconditionally downgrade modern terminals to plain "xterm".
// Preserve "", "dumb", "xterm", and "xterm-256color", and clamp unknown
// modern terminal names (e.g. xterm-ghostty, wezterm, kitty) to
// "xterm-256color".
func resolveTerm(term string) string {
	switch term {
	case "", "dumb", "xterm", "xterm-256color":
		return term
	default:
		return "xterm-256color"
	}
}
