package node

import (
	"encoding/hex"
	"io"
	"net"
	"time"

	"tunn.sh/internal/resume"
)

// resumePeekTimeout bounds the 8-byte peek that tells a resumed session apart
// from a bare client. A resume client writes its magic as the very first bytes,
// immediately behind the stream header, so it is seen almost at once; a
// *legacy* caller may instead stay silent until the node's sshd speaks first
// (OpenSSH with a ProxyCommand of a racer — `tunn dial`'s `ssh -W` relay
// fallback — withholds the caller's ident until it has seen the node's banner
// for readiness). The peek must therefore give up and serve the stream the
// bare way after this short window, so it stays bounded and never delays a
// legacy connection by more than this. The deadline is cleared once the peek
// is done.
const resumePeekTimeout = 250 * time.Millisecond

// enableResume wires the ET-style session-resume managers and starts their
// accept loops. One manager carries inner SSH sessions — shared by the relayed
// StreamSSH leg and the direct QUIC leg, so a session opened over either can
// reattach over the other — and a second carries web-terminal (StreamWeb)
// sessions, which are served differently. The managers live as long as the
// node process (not one relay connection), so a session survives a relay
// reconnect; closeResume ends them on shutdown.
func (s *innerServer) enableResume() {
	if s.resume != nil {
		return
	}
	s.resume = resume.NewManager(resume.ServerDefaults())
	s.webResume = resume.NewManager(resume.ServerDefaults())
	go s.acceptResumed(s.resume, s.serveConn)
	go s.acceptResumed(s.webResume, s.serveWeb)
}

// closeResume terminates every resumed session and stops the managers. It runs
// on node shutdown only — never on a relay reconnect.
func (s *innerServer) closeResume() {
	if s.resume != nil {
		_ = s.resume.Close()
	}
	if s.webResume != nil {
		_ = s.webResume.Close()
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

// serveMaybeResume routes one incoming byte stream: a resumed session (its
// first bytes are the resume magic) is handed to the manager m, which owns the
// transport and reattaches the logical session; anything else is passed to
// serve unchanged (bare `ssh`, a legacy browser Noise handshake, a non-resume
// `tunn dial`). A nil m (resume disabled) skips the peek entirely, so the
// non-resume path is byte-for-byte what it was.
func (s *innerServer) serveMaybeResume(c net.Conn, m *resume.Manager, serve func(net.Conn)) {
	if m == nil {
		serve(c)
		return
	}
	pc := peekResume(c)
	if len(pc.prefix) == len(resume.Magic) && resume.IsMagic(pc.prefix) {
		// Serve owns the transport for its lifetime; the logical session
		// (delivered via Accept) outlives it. Serve blocks, so it runs where
		// the caller already is one goroutine per stream.
		_ = m.Serve(pc)
		return
	}
	// Not a resume stream (or the peer stayed silent past the peek window):
	// serve it the legacy way, replaying any peeked bytes (none for a silent
	// server-speaks-first caller, whose banner is then written by the sshd).
	serve(pc)
}

// peekResume reads up to len(resume.Magic) bytes with a short deadline (cleared
// after), so the caller can tell a resume stream from a bare one without the
// relay knowing anything. Any bytes read are buffered and replayed by the
// returned conn — including a partial read or none at all when the peer stayed
// silent — so no byte is ever lost and a non-resume stream is served intact.
func peekResume(c net.Conn) *peekConn {
	buf := make([]byte, len(resume.Magic))
	_ = c.SetReadDeadline(time.Now().Add(resumePeekTimeout))
	n, _ := io.ReadFull(c, buf)
	_ = c.SetReadDeadline(time.Time{})
	return &peekConn{Conn: c, prefix: buf[:n]}
}

// peekConn is a net.Conn whose first len(prefix) bytes are served from memory
// before the underlying conn is read. Its Read replays the peeked prefix
// exactly once; every other method is the wrapped conn's.
type peekConn struct {
	net.Conn
	prefix []byte
	off    int
}

func (p *peekConn) Read(b []byte) (int, error) {
	if p.off < len(p.prefix) {
		n := copy(b, p.prefix[p.off:])
		p.off += n
		return n, nil
	}
	return p.Conn.Read(b)
}

// revokeResume closes every resumed session whose owner key was authorized
// before this key update and is not now, so a revoked caller's SSH and web
// sessions are terminated whether they are active or detached (and can no
// longer reattach during the grace TTL). The owner namespace is per manager:
// "ssh:"+fingerprint for the SSH manager, "web:"+hex(x25519) for the web one.
func (s *innerServer) revokeResume(prevFps, fps map[string]bool, prevXkeys, xkeys map[[32]byte]bool) {
	if s.resume != nil {
		for fp := range prevFps {
			if !fps[fp] {
				s.resume.CloseByOwner(sshResumeOwner(fp))
			}
		}
	}
	if s.webResume != nil {
		for xk := range prevXkeys {
			if !xkeys[xk] {
				s.webResume.CloseByOwner(webResumeOwner(xk))
			}
		}
	}
}

// sshResumeOwner is the SSH manager owner key for a caller fingerprint.
func sshResumeOwner(fp string) string { return "ssh:" + fp }

// webResumeOwner is the web manager owner key for a peer X25519 static key.
func webResumeOwner(peer [32]byte) string { return "web:" + hex.EncodeToString(peer[:]) }

// bindWebResumeOwner tags a resumed web terminal with its peer's X25519 static
// key, so a later setKeys that drops that key can close the logical session
// even after its transport detaches. A non-resume (legacy) web conn has no
// VirtualConn and is skipped; such a session is still closed via the webs map
// while it is active.
func (s *innerServer) bindWebResumeOwner(c net.Conn, peer [32]byte) {
	vc, ok := c.(*resume.VirtualConn)
	if !ok || s.webResume == nil {
		return
	}
	s.webResume.AttachOwner(vc.SID(), webResumeOwner(peer))
}
