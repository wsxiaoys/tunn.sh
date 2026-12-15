package server

import (
	"flag"
	"fmt"

	"charm.land/ssh"

	"tunn.sh/internal/skill"
	"tunn.sh/internal/store"
)

// cmdSkill prints a self-contained installer (POSIX sh by default, or Windows
// PowerShell with --ps1) for the room's agent skill. A machine with no `tunn`
// binary — a room member that is not a node — runs `ssh tunn.sh skill | sh`
// (or `ssh tunn.sh skill --ps1 | Out-String | iex` on Windows) to give the
// coding agents on it the skill. The caller's key is resolved to its room so
// the skill can name it; a key that is in no room is refused: there is no room
// for the skill to describe.
func (s *Server) cmdSkill(sess ssh.Session, args []string) int {
	res, ok, err := s.Mesh.Store.Lookup(sessionKey(sess))
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrUnavailable)
		return 1
	}
	return s.cmdSkillWithLookup(sess, args, res, ok)
}

func (s *Server) cmdSkillWithLookup(sess ssh.Session, args []string, res store.LookupResult, ok bool) int {
	fs := flag.NewFlagSet("skill", flag.ContinueOnError)
	fs.SetOutput(sess.Stderr())
	fs.Usage = func() {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: usage: skill [--ps1]")
	}
	ps1 := fs.Bool("ps1", false, "emit a Windows PowerShell installer instead of POSIX sh")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fs.Usage()
		return 2
	}
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: permission denied (this key is not in a room)")
		return 1
	}
	if *ps1 {
		fmt.Fprint(sess, skill.SnippetPS1(res.Room.ID))
		return 0
	}
	fmt.Fprint(sess, skill.Snippet(res.Room.ID))
	return 0
}
