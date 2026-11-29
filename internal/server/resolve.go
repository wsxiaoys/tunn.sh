package server

import (
	"encoding/json"
	"fmt"
	"strings"

	"charm.land/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
)

// resolveOutput is the one JSON line `resolve` prints: the node's name, its
// direct-link candidates, and its inner SSH host key. Candidates is never null
// in the output — a node reporting none prints an empty list — so the caller
// always parses a list. HostKey is omitted when the node reported none.
type resolveOutput struct {
	Name       string            `json:"name"`
	Candidates []proto.Candidate `json:"candidates"`
	HostKey    string            `json:"host_key,omitempty"`
}

// cmdResolve prints the direct-link candidates (and host key) of a node as one
// JSON line on stdout, so `tunn dial` can try them before falling back to the
// relay. It authorizes the caller with the same Mesh.Resolve check
// `direct-tcpip` uses, so a caller only learns the candidates of a node it may
// reach; an unknown, offline or denied target is an error on stderr and a
// non-zero exit. The target may be a bare name or the `tunn.sh+` / `node+`
// prefixed form.
func (s *Server) cmdResolve(sess ssh.Session, args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: usage: resolve <name>")
		return 2
	}
	name, host, err := resolveTarget(args[0])
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	t, err := s.Mesh.Resolve(sessionKey(sess), host)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	cands := t.Candidates()
	if cands == nil {
		cands = []proto.Candidate{}
	}
	b, err := json.Marshal(resolveOutput{Name: name, Candidates: cands, HostKey: t.HostKey()})
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	fmt.Fprintln(sess, string(b))
	return 0
}

// resolveTarget normalizes a resolve argument to the node name and the target
// host Mesh.Resolve expects: a bare name gets the documented `tunn.sh+` prefix,
// while an already-prefixed `tunn.sh+` / `node+` form is passed through
// unchanged, so the name is validated once, by ParseTarget.
func resolveTarget(arg string) (name, host string, err error) {
	lower := strings.ToLower(arg)
	switch {
	case strings.HasPrefix(lower, mesh.ShortPrefix), strings.HasPrefix(lower, mesh.TargetPrefix):
		host = arg
	default:
		host = mesh.ShortPrefix + arg
	}
	name, err = mesh.ParseTarget(host)
	return name, host, err
}
