package node

import (
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"tunn.sh/internal/resume"
)

// webResumePeekTimeout bounds the web-terminal resume sniff. Both kinds of web
// client speak first — a legacy browser sends its Noise message 1 and a resume
// browser sends the resume magic — so this is not a "how long to wait for a
// server-speaks-first peer" timer; it is the same 30s the Noise handshake gets
// (serveWeb's own deadline), giving a high-latency link all the time it needs
// without ever misrouting a resume client on a slow RTT.
const webResumePeekTimeout = 30 * time.Second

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

// serveMaybeResumeWeb routes one incoming web-terminal stream: a resumed
// terminal (its first bytes are the resume magic) is handed to the manager,
// which owns the transport and reattaches the logical session; anything else
// (a legacy browser's Noise message 1) is passed to serveWeb unchanged. Both
// send their first bytes at once, so the peek waits up to the full handshake
// deadline — never a short RTT timer that a high-latency link could outpace.
func (s *innerServer) serveMaybeResumeWeb(c net.Conn) {
	if s.webResume == nil {
		s.serveWeb(c)
		return
	}
	pc := peekResume(c, webResumePeekTimeout)
	if len(pc.prefix) == len(resume.Magic) && resume.IsMagic(pc.prefix) {
		_ = s.webResume.Serve(pc)
		return
	}
	s.serveWeb(pc)
}

// peekResume reads up to len(resume.Magic) bytes with deadline d (cleared
// after), so the caller can tell a resume stream from a bare one without the
// relay knowing anything. Any bytes read are buffered and replayed by the
// returned conn — including a partial read or none at all when the peer stayed
// silent — so no byte is ever lost and a non-resume stream is served intact.
func peekResume(c net.Conn, d time.Duration) *peekConn {
	buf := make([]byte, len(resume.Magic))
	_ = c.SetReadDeadline(time.Now().Add(d))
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

// transportState tracks whether the resume transport of one inner SSH
// connection is currently up. A resumed session deliberately outlives a client
// detach for the reattach grace window, but while it is detached it has no
// viewer: anything it holds exclusively for its viewer — above all a herdr
// pane's `terminal attach` child, which claims the terminal exclusively — must
// be released, or the next client's attach is refused for the whole window.
// The herdr loop parks on this state and re-attaches once the transport is
// back (see herdrAttachLoop).
//
// A nil *transportState (a non-resume connection, or a test session) is always
// up, so nothing is ever suspended for it.
type transportState struct {
	mu     sync.Mutex
	up     bool
	upCh   chan struct{} // closed and replaced each time the transport comes up
	downCh chan struct{} // closed and replaced each time it goes down
}

func newTransportState() *transportState {
	return &transportState{up: true, upCh: make(chan struct{}), downCh: make(chan struct{})}
}

// set records a transport state change; a repeated value is a no-op. It is the
// callback registered with resume.VirtualConn.OnTransport.
func (t *transportState) set(up bool) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.up == up {
		return
	}
	t.up = up
	if up {
		fmt.Fprintf(os.Stderr, "[probe] transport: up\n")
		close(t.upCh)
		t.upCh = make(chan struct{})
	} else {
		fmt.Fprintf(os.Stderr, "[probe] transport: DOWN\n")
		close(t.downCh)
		t.downCh = make(chan struct{})
	}
}

// isUp reports whether the transport is currently up.
func (t *transportState) isUp() bool {
	if t == nil {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.up
}

// down returns a channel that closes when the transport next goes down. It is
// nil (a channel that never fires) when the state is nil.
func (t *transportState) down() <-chan struct{} {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.downCh
}

// waitUp blocks while the transport is detached, returning true once it is up
// again. It returns false when clientGone or drained fires first, i.e. the
// owning session ended while detached. A transport that is already up (or a nil
// state) returns true at once.
func (t *transportState) waitUp(clientGone, drained <-chan struct{}) bool {
	if t == nil {
		return true
	}
	for {
		t.mu.Lock()
		if t.up {
			t.mu.Unlock()
			return true
		}
		wait := t.upCh
		t.mu.Unlock()
		select {
		case <-wait:
		case <-clientGone:
			return false
		case <-drained:
			return false
		}
	}
}
