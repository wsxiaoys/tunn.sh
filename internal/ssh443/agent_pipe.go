package ssh443

import "strings"

// isWindowsNamedPipe reports whether addr names a Windows named pipe
// (e.g. `\\.\pipe\openssh-ssh-agent`, `//./pipe/openssh-ssh-agent`, or
// `\\?\pipe\custom`), as opposed to an AF_UNIX socket path.
func isWindowsNamedPipe(addr string) bool {
	norm := strings.ToLower(strings.ReplaceAll(addr, "/", `\`))
	return strings.HasPrefix(norm, `\\.\pipe\`) || strings.HasPrefix(norm, `\\?\pipe\`)
}
