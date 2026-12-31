package server

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"charm.land/ssh"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// ── ProxyJump (direct-tcpip) ───────────────────────────────────────────────

type forwardData struct {
	DestAddr   string
	DestPort   uint32
	OriginAddr string
	OriginPort uint32
}

func (s *Server) handleDirectTCPIP(_ *ssh.Server, conn *gossh.ServerConn, nc gossh.NewChannel, ctx ssh.Context) {
	guard := connGuardFromContext(ctx)
	closer := serverConnCloser(conn)
	if s.shutdownCtx != nil && s.shutdownCtx.Err() != nil {
		rejectChannelBounded(guard, closer, nc, gossh.ConnectionFailed, "server shutting down")
		guard.closeUnderlying(closer)
		return
	}
	key := contextKey(ctx)
	if key == "" {
		s.metrics.IncRelayStreamRejected("unauthorized")
		rejectChannelBounded(guard, closer, nc, gossh.Prohibited, "SSH public key required")
		return
	}
	if !guard.acquireDirectTCPIP() {
		s.metrics.IncRelayStreamRejected("stream_cap")
		rejectChannelBounded(guard, closer, nc, gossh.ResourceShortage, "too many open forwards")
		return
	}
	defer guard.releaseDirectTCPIP()

	var d forwardData
	if err := gossh.Unmarshal(nc.ExtraData(), &d); err != nil {
		s.metrics.IncRelayStreamRejected("error")
		rejectChannelBounded(guard, closer, nc, gossh.ConnectionFailed, "bad forward request")
		return
	}
	_, ok, err := s.Mesh.Store.Lookup(key)
	if err != nil {
		s.metrics.IncRelayStreamRejected("unavailable")
		slog.Warn("ssh -J lookup failed", "err", err)
		rejectChannelBounded(guard, closer, nc, gossh.ConnectionFailed, store.ErrUnavailable.Error())
		return
	}
	if !ok {
		s.metrics.IncRelayStreamRejected("unauthorized")
		rejectChannelBounded(guard, closer, nc, gossh.Prohibited, mesh.ErrDenied.Error())
		return
	}
	guard.promoteToKnown()
	// A paired device reaches every node of its room, as through the relay:
	// openTarget's Mesh.Resolve applies mesh.Allowed.
	// Resolve, then open and confirm the stream before accepting the
	// channel: a node held by another edge is reached
	// through the splice, and every failure is a reject with the same
	// codes as on one edge. The dest may carry the resume marker, which
	// selects the StreamSSHResume node stream so a resumed session is routed
	// explicitly (no node-side preface sniff) — the resume magic still stays
	// end to end.
	dest, kind := d.DestAddr, proto.StreamSSH
	if h, ok := strings.CutPrefix(dest, proto.ResumeTargetPrefix); ok {
		dest, kind = h, proto.StreamSSHResume
	}
	t, stream, err := s.openTarget(ctx, key, dest, kind)
	if err != nil {
		s.metrics.IncRelayStreamRejected(relayStreamRejectReason(err))
		reason := gossh.ConnectionFailed
		if errors.Is(err, mesh.ErrDenied) {
			reason = gossh.Prohibited
		}
		rejectChannelBounded(guard, closer, nc, reason, err.Error())
		return
	}
	ch, reqs, err := nc.Accept()
	if err != nil {
		stream.Close()
		return
	}
	guard.channelOpened()
	defer guard.channelClosed()
	go gossh.DiscardRequests(reqs)
	// This edge granted the session, so it ends it when a room change
	// revokes the grant.
	pk, _ := ctx.Value(ssh.ContextKeyPublicKey).(ssh.PublicKey)
	sess := &callerSession{
		caller: key, node: t.NodeKey(), fingerprint: fingerprint(pk),
		// Off the notifying goroutine: a slow caller connection must not
		// stall the admin's action or the event subscription.
		close: func() { go func() { _ = ch.Close(); stream.Close() }() },
	}
	remove := s.callers.add(t.Room(), sess)
	defer remove()
	stream.Relay(ch, ch.CloseWrite)
	// The session has ended. If the node closed it — the node enforces the
	// caller keys too, and its close tears the caller's splice down — before
	// this edge's re-check ran, the re-check found nothing to end and logged
	// nothing; record the revocation here so it is never lost.
	s.callers.closed(t.Room(), sess)
}

// openTarget resolves host for key (waking an offline upstream-backed node
// if configured) and opens a stream of kind to it. If Open reports
// mesh.ErrOffline (for example after an inter-edge splice hit a stale lease),
// it attempts one wake, re-resolves, and re-opens once.
func (s *Server) openTarget(ctx context.Context, key, host, kind string) (*mesh.Target, *mesh.Stream, error) {
	t, err := s.wakeOffline(ctx, key, host)
	if err != nil {
		return nil, nil, err
	}
	return s.openStreamWithStaleWake(ctx, key, host, t, kind, nil, "", 0)
}

func relayStreamRejectReason(err error) string {
	switch {
	case errors.Is(err, mesh.ErrTooManyStreams):
		return "stream_cap"
	case errors.Is(err, mesh.ErrOffline):
		return "node_offline"
	case errors.Is(err, mesh.ErrDenied):
		return "unauthorized"
	case errors.Is(err, mesh.ErrUnsupported):
		return "unsupported"
	case errors.Is(err, store.ErrUnavailable):
		return "unavailable"
	default:
		return "error"
	}
}
