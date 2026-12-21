package listener

import (
	"context"
	"net"
	"time"

	"tunn.sh/internal/x/link/internal/resume"
)

func resumeServerConfig(graceTTL time.Duration) resume.Config {
	cfg := resume.ServerDefaults()
	if graceTTL > 0 {
		cfg.GraceTTL = graceTTL
		if cfg.ReapInterval > graceTTL/4 {
			cfg.ReapInterval = max(50*time.Millisecond, graceTTL/4)
		}
	}
	return cfg
}

// acceptResumed serves each newly opened session of m (the callee side of a
// logical resumed stream) via OnStream, for the session's whole life.
func (l *Listener) acceptResumed(m *resume.Manager) {
	for {
		vc, err := m.Accept()
		if err != nil {
			return // manager closed
		}
		if l.onStream != nil {
			go l.onStream(context.Background(), vc)
		} else {
			_ = vc.Close()
		}
	}
}

// ServeResume feeds one transport straight to the session-resume manager: a
// StreamSSHResume stream, or a direct-QUIC stream whose hello declared the
// resume flag. The manager owns the transport for its life; the logical
// session (delivered via OnStream) outlives it. ServeResume blocks, so it runs
// where the caller is already one goroutine per stream. When resume is
// disabled (or l is nil), it falls back to OnStream (or closes c).
func (l *Listener) ServeResume(c net.Conn) {
	if l == nil {
		_ = c.Close()
		return
	}
	if l.resume == nil {
		if l.onStream != nil {
			l.onStream(context.Background(), c)
		} else {
			_ = c.Close()
		}
		return
	}
	_ = l.resume.Serve(c)
}

// ResumeEnabled reports whether the session-resume manager is active. Nil-safe.
func (l *Listener) ResumeEnabled() bool {
	return l != nil && l.resume != nil
}

// IsResumedConn reports whether c is a logical resumed session handed out by
// the resume manager.
func IsResumedConn(c net.Conn) bool {
	_, ok := c.(*resume.VirtualConn)
	return ok
}

// IsResumedConn reports whether c is a logical resumed session handed out by
// the resume manager.
func (l *Listener) IsResumedConn(c net.Conn) bool {
	return IsResumedConn(c)
}

// AttachResumeOwner tags a resumed session with an owner identifier (e.g. a
// caller key fingerprint), so CloseResumeByOwner can close it even while
// detached. Returns false if c is not a resumed session, owner is empty, or
// resume is disabled. Nil-safe.
func (l *Listener) AttachResumeOwner(c net.Conn, owner string) bool {
	if l == nil || l.resume == nil || owner == "" {
		return false
	}
	vc, ok := c.(*resume.VirtualConn)
	if !ok {
		return false
	}
	l.resume.AttachOwner(vc.SID(), owner)
	return true
}

// CloseResumeByOwner closes every resumed session owned by owner (active or
// detached). Nil-safe.
func (l *Listener) CloseResumeByOwner(owner string) {
	if l == nil || l.resume == nil || owner == "" {
		return
	}
	l.resume.CloseByOwner(owner)
}

// CloseAllResumeSessions gracefully closes every active or detached resumed
// session and reports how many were closed. Nil-safe.
func (l *Listener) CloseAllResumeSessions() int {
	if l == nil || l.resume == nil {
		return 0
	}
	return l.resume.CloseGracefulAll()
}

// BusyResumeSessions reports how many resumed sessions carried traffic within
// quietWindow, plus the most recent activity timestamp (zero when none).
// Nil-safe.
func (l *Listener) BusyResumeSessions(quietWindow time.Duration) (int, time.Time) {
	if l == nil || l.resume == nil {
		return 0, time.Time{}
	}
	return l.resume.BusySessions(quietWindow)
}

// ResumeSessionCount reports the number of live (active + detached) sessions in
// the session-resume manager. Nil-safe.
func (l *Listener) ResumeSessionCount() int {
	if l == nil || l.resume == nil {
		return 0
	}
	return l.resume.SessionCount()
}
