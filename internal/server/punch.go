package server

import (
	"errors"
	"fmt"
	"io"
	"time"

	"charm.land/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
)

// punchTimeout bounds one punch signaling exchange: a caller that never sends
// its request or reads its answer, or a node that never answers, must not pin a
// node stream. It is a variable so a test can shorten it.
var punchTimeout = 5 * time.Second

// cmdPunch is `ssh tunn.sh punch <name>`: it opens a StreamPunch stream to the
// node and proxies the caller's bytes to it and back, so `tunn dial` can
// exchange the punch signaling (a PunchReq line and a PunchResp line) over the
// relay-authenticated path before it tries a direct link. The relay never
// parses the signaling — it is a plain byte proxy — so the node's host key and
// the one-time token stay end to end.
//
// It authorizes the caller with the same Mesh.Resolve check `resolve` uses, and
// opens the stream through Mesh.OpenWithPayload with the caller's request
// pipelined behind the open, so a cross-edge stream has the holding edge forward
// the PunchReq to the node one inter-edge round trip sooner. It refuses a node
// whose client does not serve StreamPunch (an old node) before reading the
// caller's request. Every failure — unknown, offline or denied target, or an old
// node — is an error on stderr and a non-zero exit, so the caller falls back to
// the relay.
func (s *Server) cmdPunch(sess ssh.Session, args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: usage: punch <name>")
		return 2
	}
	_, host, err := resolveTarget(args[0])
	if err != nil {
		writePunchErr(sess, err)
		return 1
	}
	t, err := s.Mesh.Resolve(sessionKey(sess), host)
	if err != nil {
		writePunchErr(sess, err)
		return 1
	}
	// Refuse an old node before touching the caller's stdin: the caller only
	// writes its PunchReq once the stream is up, so a node that cannot serve
	// StreamPunch must fail here, not after a read that never returns.
	if !t.Serves(proto.StreamPunch) {
		writePunchErr(sess, mesh.Unsupported(proto.StreamPunch))
		return 1
	}
	// Read the caller's one-line PunchReq raw, so the relay stays a blind
	// forwarder: never parse the signaling here. proto.ReadRawLine bounds the
	// line, punchTimeout bounds the wait for it. The returned line keeps its
	// terminating '\n', so the node's line reader frames it as written.
	reqLine, err := readPunchReq(sess, punchTimeout)
	if err != nil {
		fmt.Fprintf(sess.Stderr(), "tunn.sh: punch: %v\n", err)
		return 1
	}
	stream, err := s.Mesh.OpenWithPayload(t, proto.StreamPunch, reqLine)
	if err != nil {
		writePunchErr(sess, err)
		return 1
	}
	defer stream.Close()

	// Bound the exchange. When the timer fires, closing the node stream
	// unblocks the answer copy below and closing the session unblocks the
	// caller.
	timer := time.AfterFunc(punchTimeout, func() {
		stream.Close()
		_ = sess.Close()
	})
	defer timer.Stop()

	// The PunchReq was written with the stream; the node's answer (PunchResp)
	// is the part we wait on, and the node closes the stream once it has
	// answered.
	_, _ = io.Copy(sess, stream)
	return 0
}

// punchExchange runs one punch signaling exchange for a caller that reached the
// relay over the multiplexed signal stream (`ssh -T <relay> signal`): it opens a
// StreamPunch to the target with the caller's raw PunchReq line pipelined behind
// the open, then returns the node's raw PunchResp line. The relay never parses
// reqLine — the signaling stays opaque end to end. Every failure (unknown,
// offline or denied target, an old node, or a timeout) is an error, matching
// cmdPunch's contract.
func (s *Server) punchExchange(key, arg string, reqLine []byte) ([]byte, error) {
	_, host, err := resolveTarget(arg)
	if err != nil {
		return nil, err
	}
	t, err := s.Mesh.Resolve(key, host)
	if err != nil {
		return nil, err
	}
	if !t.Serves(proto.StreamPunch) {
		return nil, mesh.Unsupported(proto.StreamPunch)
	}
	stream, err := s.Mesh.OpenWithPayload(t, proto.StreamPunch, reqLine)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	timer := time.AfterFunc(punchTimeout, stream.Close)
	defer timer.Stop()
	line, err := proto.ReadRawLine(stream)
	if err != nil {
		return nil, err
	}
	return line, nil
}

// readPunchReq reads the caller's one-line PunchReq raw — the relay never parses
// the signaling, so it stays end to end — bounded by maxPunchLine bytes and by
// timeout, so a caller that never writes does not pin the command. The line
// keeps its terminating '\n': it is forwarded to the node as the caller wrote
// it, and the node's line reader needs the newline to frame it. On the timer it
// closes the session, which unblocks the read.
func readPunchReq(sess ssh.Session, timeout time.Duration) ([]byte, error) {
	timedOut := make(chan struct{})
	timer := time.AfterFunc(timeout, func() {
		close(timedOut)
		_ = sess.Close()
	})
	defer timer.Stop()
	line, err := proto.ReadRawLine(sess)
	select {
	case <-timedOut:
		return nil, errors.New("timed out reading the punch request")
	default:
	}
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

// writePunchErr reports a single-shot punch refusal both as a structured
// PunchResp line on stdout (so callers classify the refusal by Code without
// parsing stderr) and as a human-readable line on stderr.
func writePunchErr(sess ssh.Session, err error) {
	msg := fmt.Sprintf("tunn.sh: %v", err)
	_ = proto.WritePunchLine(sess, proto.PunchResp{
		OK:    false,
		Error: msg,
		Code:  signalErrorCode(err),
	})
	fmt.Fprintln(sess.Stderr(), msg)
}
