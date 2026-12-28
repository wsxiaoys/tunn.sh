package server

import (
	"context"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"charm.land/ssh"

	"tunn.sh/internal/proto"
)

// diagTimeout bounds one diagnostic session: a caller that never hangs up, or a
// node that never answers, must not pin a node stream. The node additionally
// bounds its own side (internal/diag MaxSession), so this is the outer cap. It
// is a variable so a test can shorten it.
var diagTimeout = 30 * time.Second

// cmdDiag is `ssh tunn.sh diag <name>`: it opens a StreamDiag stream to the
// node and proxies the caller's bytes to it and back, so a caller can run the
// internal/diag protocol (echo pings and bounded bandwidth phases) on one
// uniform diagnostic stream over the central relay — no SSH session, no
// route-specific logic.
//
// It authorizes the caller with the same Mesh.Resolve check `punch` and
// `resolve` use, and opens the stream through Mesh.Open, which reuses the
// inter-edge splice when the node is held by another edge, bypasses the
// per-node data stream rate limit and concurrency cap (StreamDiag is a
// diagnostic stream), and refuses a node whose client
// does not serve StreamDiag (an old node) with a clean error. Every failure —
// unknown, offline or denied target, or an old node — is an error on stderr and
// a non-zero exit, so a caller learns immediately that diagnostics are
// unsupported rather than feeding diag bytes into a shell.
func (s *Server) cmdDiag(sess ssh.Session, args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: usage: diag <name>")
		return 2
	}
	_, host, err := resolveTarget(args[0])
	if err != nil {
		s.metrics.IncSignal("diag", signalErrorResult(err))
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	caller := sessionKey(sess)
	t, err := s.Mesh.Resolve(caller, host)
	if err != nil {
		s.metrics.IncSignal("diag", signalErrorResult(err))
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	var ctx context.Context = context.Background()
	if sc := sess.Context(); sc != nil {
		ctx = sc
	}
	stream, err := s.Mesh.Open(ctx, t, proto.StreamDiag)
	if err != nil {
		s.metrics.IncSignal("diag", signalErrorResult(err))
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", err)
		return 1
	}
	defer stream.Close()

	// Register the active diagnostic session in s.callers so revoking the
	// caller or node tears it down promptly, matching handleDirectTCPIP.
	var cs *callerSession
	if s.callers != nil {
		cs = &callerSession{
			caller: caller, node: t.NodeKey(), fingerprint: fingerprint(sess.PublicKey()),
			close: func() { go func() { stream.Close(); _ = sess.Close() }() },
		}
		remove := s.callers.add(t.Room(), cs)
		defer remove()
	}

	// Bound the session. When the timer fires, closing the node stream unblocks
	// the answer copy below and closing the session unblocks the caller-side
	// copy.
	var timedOut atomic.Bool
	timer := time.AfterFunc(diagTimeout, func() {
		timedOut.Store(true)
		stream.Close()
		_ = sess.Close()
	})
	defer timer.Stop()

	// The caller speaks the diag protocol; the node answers. The caller-side
	// copy ends when the caller closes its stdin, or when handleSession closes
	// the session after this returns.
	go func() {
		_, _ = io.Copy(stream, sess)
	}()
	_, err = io.Copy(sess, stream)
	// Disarm before s.callers.closed, whose store lookup can span the timeout
	// boundary and would otherwise flip a clean finish into "timeout".
	timer.Stop()
	if s.callers != nil && cs != nil {
		s.callers.closed(t.Room(), cs)
	}
	switch {
	case timedOut.Load():
		s.metrics.IncSignal("diag", "timeout")
	case err != nil:
		s.metrics.IncSignal("diag", signalErrorResult(err))
	default:
		s.metrics.IncSignal("diag", "ok")
	}
	return 0
}
