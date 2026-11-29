package server

import (
	"context"
	"log"
	"time"
)

const (
	// drainTimeout bounds how long a draining edge waits for its live
	// streams to end. It must stay comfortably under the platform's
	// kill_timeout (operator config), the grace period
	// between SIGTERM and SIGKILL: drainTimeout plus leaseReleaseTimeout
	// must leave room for the process to exit on its own.
	drainTimeout = 8 * time.Second
	// leaseReleaseTimeout bounds the wait, once the node tunnels are
	// closed, for their leases to be removed; past it they expire by TTL.
	leaseReleaseTimeout = 1 * time.Second
	// drainPoll paces the drain's checks of the live streams.
	drainPoll = 50 * time.Millisecond
)

// Drain is the edge's graceful shutdown on SIGTERM. It stops accepting new
// work (the SSH, web and inter-edge listeners close; live connections stay
// up), waits up to drainTimeout for this edge's live streams to end
// (Mesh.LiveStreams: on the nodes it holds, and the caller streams it splices
// out to nodes held elsewhere), then closes what remains: the node tunnels,
// whose normal close removes their leases so the nodes reconnect to another
// edge, and the streams on them. With no live stream it returns at once.
// Authorization keeps running throughout: a caller revoked while draining
// is still closed.
func (s *Server) Drain() {
	s.drain(drainTimeout)
}

func (s *Server) drain(timeout time.Duration) {
	start := time.Now()
	s.stopAccepting()
	live := s.Mesh.LiveStreams()
	log.Printf("draining: %d live stream(s) (%d local, %d spliced out), %d node(s); up to %s",
		live.Total(), live.Local, live.SplicedOut, s.Mesh.HeldNodes(), timeout)
	deadline := start.Add(timeout)
	for live.Total() > 0 && time.Now().Before(deadline) {
		time.Sleep(drainPoll)
		live = s.Mesh.LiveStreams()
	}
	if n := live.Total(); n > 0 {
		log.Printf("drain: %s bound reached with %d live stream(s): closing them", timeout, n)
	} else {
		log.Printf("drain: no live stream after %s", time.Since(start).Round(time.Millisecond))
	}
	s.closeAll()
	release := time.Now().Add(leaseReleaseTimeout)
	for s.Mesh.HeldNodes() > 0 && time.Now().Before(release) {
		time.Sleep(drainPoll)
	}
	if n := s.Mesh.HeldNodes(); n > 0 {
		log.Printf("drain: %d node lease(s) not released; they expire by TTL", n)
	}
	log.Printf("drained in %s", time.Since(start).Round(time.Millisecond))
}

// stopAccepting closes the listeners only. An already canceled context makes
// Shutdown close the listeners and return without waiting: neither server
// closes its active connections there (the relay's WebSockets are hijacked,
// so http.Server does not track them at all).
func (s *Server) stopAccepting() {
	now, cancel := context.WithCancel(context.Background())
	cancel()
	_ = s.SSH.Shutdown(now)
	if s.Web != nil {
		_ = s.Web.Shutdown(now)
	}
	if s.InterEdge != nil {
		_ = s.InterEdge.Close()
	}
	if s.stunPC != nil {
		s.stunStop()
		_ = s.stunPC.Close()
	}
}

// closeAll ends every connection left: SSH (node tunnels, ssh -J callers,
// the TUI), the relay's, and the sessions to peer edges.
func (s *Server) closeAll() {
	_ = s.SSH.Close()
	if s.Web != nil {
		_ = s.Web.Close()
	}
	if s.Peers != nil {
		s.Peers.Close()
	}
}
