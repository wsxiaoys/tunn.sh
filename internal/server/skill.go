package server

import (
	"fmt"

	"charm.land/ssh"

	"tunn.sh/internal/skill"
	"tunn.sh/internal/store"
)

// cmdSkill prints a self-contained POSIX sh installer for the room's agent
// skill. A machine with no `tunn` binary — a room member that is not a node —
// runs `ssh tunn.sh skill | sh` to give the coding agents on it the skill. The
// caller's key is resolved to its room so the skill can name it; a key that is
// in no room is refused: there is no room for the skill to describe.
func (s *Server) cmdSkill(sess ssh.Session) int {
	room, _, ok, err := s.Mesh.Store.Lookup(sessionKey(sess))
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrUnavailable)
		return 1
	}
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: permission denied (this key is not in a room)")
		return 1
	}
	fmt.Fprint(sess, skill.Snippet(room.ID))
	return 0
}
