package server

import (
	"fmt"

	"charm.land/ssh"

	"tunn.sh/internal/sshconfig"
)

// cmdSSHConfig prints a self-contained POSIX sh installer for the managed ssh
// config block. A machine with no `tunn` binary (a room owner that is not a
// node) runs `ssh tunn.sh ssh-config | sh` to get the short
// `ssh tunn.sh+<name>` form. No IdentityFile: the caller is not enrolling a
// node, so the block is just `Host tunn.sh+*` → `ProxyJump tunn.sh`.
func (s *Server) cmdSSHConfig(sess ssh.Session) int {
	fmt.Fprint(sess, sshconfig.Snippet(s.Public.Host, s.Public.Port, ""))
	return 0
}
