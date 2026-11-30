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
// direct-link candidates, its inner SSH host key, and the diagnostic metadata
// `tunn ping` reports (NAT class, holding-edge region, served stream kinds).
// Candidates is never null in the output — a node reporting none prints an
// empty list — so the caller always parses a list. It is proto.ResolveInfo so
// the caller decodes exactly what the server wrote.
type resolveOutput = proto.ResolveInfo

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
	out, err := s.resolveInfo(sessionKey(sess), args[0])
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	b, err := json.Marshal(out)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	fmt.Fprintln(sess, string(b))
	return 0
}

// resolveInfo builds the metadata a `resolve` answers with for arg: the node's
// name, direct-link candidates, inner SSH host key and diagnostic metadata. It
// is shared by the single-shot `resolve` command and the multiplexed `signal`
// command's resolve op. It authorizes the caller with the same Mesh.Resolve
// check `direct-tcpip` uses.
func (s *Server) resolveInfo(key, arg string) (resolveOutput, error) {
	name, host, err := resolveTarget(arg)
	if err != nil {
		return resolveOutput{}, err
	}
	t, err := s.Mesh.Resolve(key, host)
	if err != nil {
		return resolveOutput{}, err
	}
	cands := t.Candidates()
	if cands == nil {
		cands = []proto.Candidate{}
	}
	out := resolveOutput{Name: name, Candidates: cands, HostKey: t.HostKey()}
	// The diagnostic metadata (NAT class, holding-edge region, served stream
	// kinds) rides the room's online view, which the target always appears in
	// (Resolve just authorized it). A node held by another edge is reported
	// from its lease, so the caller learns it uniformly on any edge.
	for _, n := range s.Mesh.Online(t.Room()) {
		if n.Key == t.NodeKey() {
			out.NAT, out.Region, out.Streams = n.NAT, n.Region, n.Kinds
			break
		}
	}
	return out, nil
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
