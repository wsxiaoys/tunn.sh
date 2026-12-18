package node

import (
	"net"
	"os"
	"strings"
	"time"

	"tunn.sh/internal/x/link/resume"
)

func resumeServerConfig() resume.Config {
	cfg := resume.ServerDefaults()
	if raw := strings.TrimSpace(os.Getenv("TUNN_RESUME_GRACE_TTL")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			cfg.GraceTTL = d
			if cfg.ReapInterval > d/4 {
				cfg.ReapInterval = max(50*time.Millisecond, d/4)
			}
		}
	}
	return cfg
}

// enableResume wires the ET-style session-resume manager and starts its accept
// loop. It carries inner SSH sessions — shared by the relayed StreamSSHResume
// leg and the direct QUIC leg, so a session opened over either can reattach
// over the other. The manager lives as long as the node process (not one relay
// connection), so a session survives a relay reconnect; closeResume ends it on
// shutdown.
func (s *innerServer) enableResume() {
	if s.resume != nil {
		return
	}
	s.resume = resume.NewManager(resumeServerConfig())
	go s.acceptResumed(s.resume, s.serveConn)
}

// closeResume terminates every resumed session and stops the manager. It runs
// on node shutdown only — never on a relay reconnect.
func (s *innerServer) closeResume() {
	if s.resume != nil {
		_ = s.resume.Close()
	}
}

// acceptResumed serves each newly opened session of m (the node side of a
// logical resumed stream) with serve, for the session's whole life.
func (s *innerServer) acceptResumed(m *resume.Manager, serve func(net.Conn)) {
	for {
		vc, err := m.Accept()
		if err != nil {
			return // manager closed
		}
		go serve(vc)
	}
}

// serveResume feeds one transport straight to the SSH resume manager: a
// StreamSSHResume stream, or a direct-QUIC stream whose hello declared the
// resume flag. The routing is explicit (the stream kind or the hello flag), so
// there is no sniff and no timer — a resumed session works at any RTT. The
// manager owns the transport for its life; the logical session (delivered via
// Accept) outlives it. Serve blocks, so it runs where the caller is already one
// goroutine per stream. A nil manager (resume disabled) falls back to the bare
// sshd, so an unexpected resume stream is still served rather than dropped.
func (s *innerServer) serveResume(c net.Conn, m *resume.Manager) {
	if m == nil {
		s.serveConn(c)
		return
	}
	_ = m.Serve(c)
}

// revokeResume closes every resumed session whose owner key was authorized
// before this key update and is not now, so a revoked caller's SSH sessions
// are terminated whether they are active or detached (and can no longer
// reattach during the grace TTL).
func (s *innerServer) revokeResume(prevFps, fps map[string]bool) {
	if s.resume != nil {
		for fp := range prevFps {
			if !fps[fp] {
				s.resume.CloseByOwner(sshResumeOwner(fp))
			}
		}
	}
}

// sshResumeOwner is the SSH manager owner key for a caller fingerprint.
func sshResumeOwner(fp string) string { return "ssh:" + fp }
