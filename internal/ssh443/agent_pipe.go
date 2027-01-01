package ssh443

import "strings"

// NormalizeWindowsNamedPipe reports whether addr names a valid Windows named
// pipe and returns its canonical Win32 path (`\\.\pipe\<name>` or
// `\\?\pipe\<name>`).
//
// In addition to standard `\\.\pipe\...`, `\\?\pipe\...`, `//./pipe/...`, and
// `//?/pipe/...` forms, it accepts single-leading-backslash `\.\pipe\...` and
// `\?\pipe\...` (and `/./pipe/...`, `/?/pipe/...`) forms emitted by
// Win32-OpenSSH `ssh -G` when a user writes `IdentityAgent \\.\pipe\...` in
// ssh_config. Bare prefixes without a non-empty pipe name, NUL bytes, empty
// segments, and `.` / `..` traversal segments are rejected so callers never
// open the NPFS root directory (`\Device\NamedPipe\`).
func NormalizeWindowsNamedPipe(addr string) (string, bool) {
	replaced := strings.ReplaceAll(addr, "/", `\`)
	lower := strings.ToLower(replaced)
	var canonPrefix, suffix string
	switch {
	case strings.HasPrefix(lower, `\\.\pipe\`):
		canonPrefix = `\\.\pipe\`
		suffix = replaced[len(`\\.\pipe\`):]
	case strings.HasPrefix(lower, `\\?\pipe\`):
		canonPrefix = `\\?\pipe\`
		suffix = replaced[len(`\\?\pipe\`):]
	case strings.HasPrefix(lower, `\.\pipe\`):
		canonPrefix = `\\.\pipe\`
		suffix = replaced[len(`\.\pipe\`):]
	case strings.HasPrefix(lower, `\?\pipe\`):
		canonPrefix = `\\?\pipe\`
		suffix = replaced[len(`\?\pipe\`):]
	default:
		return "", false
	}
	if strings.TrimSpace(suffix) == "" || strings.ContainsRune(suffix, 0) {
		return "", false
	}
	for _, seg := range strings.Split(suffix, `\`) {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
	}
	return canonPrefix + suffix, true
}

// isWindowsNamedPipe reports whether addr names a valid Windows named pipe
// rather than an AF_UNIX socket path.
func isWindowsNamedPipe(addr string) bool {
	_, ok := NormalizeWindowsNamedPipe(addr)
	return ok
}
