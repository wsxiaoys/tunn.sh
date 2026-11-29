package server

import (
	"fmt"
	"io"
	"time"

	"charm.land/ssh"

	"tunn.sh/internal/proto"
)

// punchTimeout bounds one punch signaling exchange: a caller that never reads
// its answer, or a node that never answers, must not pin a node stream. It is
// a variable so a test can shorten it.
var punchTimeout = 5 * time.Second

// cmdPunch is `ssh tunn.sh punch <name>`: it opens a StreamPunch stream to the
// node and proxies the caller's bytes to it and back, so `tunn dial` can
// exchange the punch signaling (a PunchReq line and a PunchResp line) over the
// relay-authenticated path before it tries a direct link. The relay never
// parses the signaling — it is a plain byte proxy — so the node's host key and
// the one-time token stay end to end.
//
// It authorizes the caller with the same Mesh.Resolve check `resolve` uses, and
// opens the stream through Mesh.Open, which reuses the inter-edge splice when
// the node is held by another edge and refuses a node whose client does not
// serve StreamPunch (an old node). Every failure — unknown, offline or denied
// target, or an old node — is an error on stderr and a non-zero exit, so the
// caller falls back to the relay.
func (s *Server) cmdPunch(sess ssh.Session, args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: usage: punch <name>")
		return 2
	}
	_, host, err := resolveTarget(args[0])
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	t, err := s.Mesh.Resolve(sessionKey(sess), host)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	stream, err := s.Mesh.Open(t, proto.StreamPunch)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	defer stream.Close()

	// Bound the exchange. When the timer fires, closing the node stream
	// unblocks the answer copy below and closing the session unblocks the
	// caller-side copy.
	timer := time.AfterFunc(punchTimeout, func() {
		stream.Close()
		_ = sess.Close()
	})
	defer timer.Stop()

	// The caller writes a PunchReq; the node's answer (PunchResp) is the part
	// we wait on, and the node closes the stream once it has answered. The
	// caller-side copy ends when the caller closes its stdin, or when handleSession
	// closes the session after this returns.
	go func() {
		_, _ = io.Copy(stream, sess)
		_ = sess.CloseWrite()
	}()
	_, _ = io.Copy(sess, stream)
	return 0
}
