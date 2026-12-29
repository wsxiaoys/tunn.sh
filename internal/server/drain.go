package server

import (
	"context"
	"log/slog"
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
	slog.Info("drain started", "live_streams", live.Total(), "local_streams", live.Local, "spliced_out", live.SplicedOut, "held_nodes", s.Mesh.HeldNodes(), "timeout", timeout)
	deadline := start.Add(timeout)
	for live.Total() > 0 && time.Now().Before(deadline) {
		time.Sleep(drainPoll)
		live = s.Mesh.LiveStreams()
	}
	if n := live.Total(); n > 0 {
		slog.Warn("drain timeout reached", "timeout", timeout, "live_streams", n)
	} else {
		slog.Info("drain streams cleared", "duration", time.Since(start).Round(time.Millisecond))
	}
	s.closeAll()
	release := time.Now().Add(leaseReleaseTimeout)
	for s.Mesh.HeldNodes() > 0 && time.Now().Before(release) {
		time.Sleep(drainPoll)
	}
	if n := s.Mesh.HeldNodes(); n > 0 {
		slog.Warn("drain node leases remaining", "held_nodes", n)
	}
	s.stopBackground()
	slog.Info("drain completed", "duration", time.Since(start).Round(time.Millisecond))
}

// Close immediately stops accepting new connections, closes active listeners
// and connections, and terminates background loops (caller sweeper, STUN
// server, and Redis mesh/client). It is safe to call more than once and on a
// partially initialized Server.
func (s *Server) Close() error {
	s.stopAccepting()
	s.closeAll()
	s.stopBackground()
	return nil
}

// stopAccepting closes the listeners and releases public expose routes. For
// SSH, we close the recorded listeners directly instead of calling
// s.SSH.Shutdown(now): charm.land/ssh's Shutdown always spawns a goroutine
// calling connWg.Wait() even with an already-canceled context, which races
// with trackConn's connWg.Add(1) for connections finishing auth at the same
// moment. Live SSH connections stay open until closeAll() calls s.SSH.Close(),
// except expose@ tunnels torn down by s.Expose.Close() so their Redis leases
// are removed immediately alongside closing s.Web and s.InterEdge instead of
// blackholing behind the closed inter-edge listener during drainTimeout. For
// Web and Metrics, an already canceled context makes http.Server.Shutdown
// close the listeners and return without waiting (the relay's WebSockets are
// hijacked, so http.Server does not track them at all).
func (s *Server) stopAccepting() {
	s.sshListenersMu.Lock()
	sshListeners := s.sshListeners
	s.sshListeners = nil
	s.sshListenersMu.Unlock()
	for _, ln := range sshListeners {
		_ = ln.Close()
	}
	now, cancel := context.WithCancel(context.Background())
	cancel()
	if s.Web != nil {
		_ = s.Web.Shutdown(now)
	}
	if s.Metrics != nil {
		_ = s.Metrics.Shutdown(now)
	}
	if s.InterEdge != nil {
		_ = s.InterEdge.Close()
	}
	if s.Expose != nil {
		s.Expose.Close()
	}
	if s.stunPC != nil {
		if s.stunStop != nil {
			s.stunStop()
		}
		_ = s.stunPC.Close()
	}
}

// closeAll ends every connection left: SSH (node tunnels, ssh -J callers,
// the TUI), the relay's, and the sessions to peer edges.
func (s *Server) closeAll() {
	if s.shutdownCancel != nil {
		s.shutdownCancel()
	}
	if s.SSH != nil {
		_ = s.SSH.Close()
	}
	if s.Web != nil {
		_ = s.Web.Close()
	}
	if s.Metrics != nil {
		_ = s.Metrics.Close()
	}
	if s.Peers != nil {
		s.Peers.Close()
	}
	if s.InterEdge != nil {
		s.InterEdge.CloseSessions()
	}
}

// stopBackground terminates the server's background loops (caller sweeper,
// in-flight wake requests, and Redis mesh/client). Idempotent so Close and
// Drain can be called safely.
func (s *Server) stopBackground() {
	s.stopOnce.Do(func() {
		if s.shutdownCancel != nil {
			s.shutdownCancel()
		}
		if s.sweepStop != nil {
			s.sweepStop()
		}
		if s.LivePush != nil {
			s.LivePush.Close()
		}
		if s.Expose != nil {
			s.Expose.Close()
		}
		if s.Mesh != nil {
			s.Mesh.Close()
			if s.Mesh.Push != nil {
				s.Mesh.Push.Close()
			}
		}
		if s.meshStop != nil {
			s.meshStop()
		}
	})
}
