package ssh443

import "strings"

// IdentityFlags extracts the identity files from an ssh command prefix: the
// value after each -i/-identity, so a ProxyCommand can authenticate the :443
// upgrade with the same key stock ssh would use. An `-i<path>` glued form is
// also recognised.
func IdentityFlags(sshCmd []string) []string {
	var out []string
	for i := 0; i < len(sshCmd); i++ {
		switch {
		case sshCmd[i] == "-i" || sshCmd[i] == "-identity":
			if i+1 < len(sshCmd) {
				out = append(out, sshCmd[i+1])
				i++
			}
		case strings.HasPrefix(sshCmd[i], "-i") && len(sshCmd[i]) > 2:
			out = append(out, sshCmd[i][2:])
		}
	}
	return out
}

// ProxyCommand renders the ssh ProxyCommand value that tunnels an ssh
// connection through the :443 endpoint: `<exe> _ssh443 [-i <id>]… <url>`, with
// every argument shell-quoted because ssh runs it through a shell.
func ProxyCommand(exe, url string, identities []string) string {
	parts := []string{shellQuote(exe), "_ssh443"}
	for _, id := range identities {
		parts = append(parts, "-i", shellQuote(id))
	}
	parts = append(parts, shellQuote(url))
	return strings.Join(parts, " ")
}

// shellQuote quotes s for /bin/sh when it contains anything that would
// otherwise be interpreted.
func shellQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"\\$`&|;<>()*?[]{}~!#") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
