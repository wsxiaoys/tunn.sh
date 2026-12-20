package dial

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
)

// earlyRedialTimeout bounds the 1-RTT fallback a rejected 0-RTT attempt
// triggers: quic.Conn.NextConnection waits for the (already in flight)
// handshake, then a fresh stream is opened on it.
const earlyRedialTimeout = 5 * time.Second

var errEarlyAlreadyDone = errors.New("earlyLink: already done")

// earlyLink adds transparent 0-RTT rejection recovery to a QUIC direct link.
//
// On tunn-direct/3 a repeat dial resumes the node's TLS session so the caller
// can send its first byte in 0-RTT (the resume magic, a diagnostic ping, or the
// SSH client's reply to the banner) and the connect costs 0 RTTs instead of 1.
// If the node rejects the attempt — its session-ticket key rotated, e.g. after
// a restart — quic-go resets the early stream and every 0-RTT byte is lost, so
// a naive caller would see a dead session. earlyLink keeps those bytes buffered
// and, on the first reset (quic.Err0RTTRejected), opens a fresh stream on the
// connection's 1-RTT fallback (quic.Conn.NextConnection) and replays them, so
// the caller sees one continuous working stream and no error.
//
// Buffering stops at the first successful read, so a healthy 0-RTT link pays
// nothing after its first response and a plain 1-RTT link pays only a small
// copy. One reader and one writer are assumed, matching how a direct link is
// consumed (io.Copy in each direction).
type earlyLink struct {
	mu   sync.Mutex
	st   *quic.Stream
	conn *quic.Conn
	wbuf []byte
	// done is set once no rejection can follow (a read succeeded, or the link
	// already recovered): buffering and recovery are disabled from then on.
	done bool
	// closed is set by close() so in-flight recovery aborts promptly and never
	// installs a newly opened stream or connection.
	closed bool
	// recovering is non-nil while one goroutine runs 1-RTT fallback recovery
	// without holding mu; concurrent readers/writers wait on <-recovering.
	recovering     chan struct{}
	recoverErr     error
	recoverCtx     context.Context
	recoverCancel  context.CancelFunc
	recoveringSt   *quic.Stream
	recoveringConn *quic.Conn
	// settled is closed once done becomes true (first read succeeded or 1-RTT
	// recovery completed), so a 0-RTT handshake watchdog knows the link is live
	// even if 0-RTT was rejected and replaced via NextConnection.
	settled    chan struct{}
	settleOnce sync.Once
	// readDeadline and writeDeadline are the last stream deadlines the caller
	// set, re-applied separately to the recovered stream so bounded reads and
	// writes stay bounded across a 0-RTT rejection.
	readDeadline  time.Time
	writeDeadline time.Time
	// writeClosed records whether closeWrite was called before 0-RTT recovery
	// finished so the recovered stream also receives the half-close after wbuf
	// is replayed.
	writeClosed bool
}

// newEarlyLink wraps a freshly opened direct stream that may have carried 0-RTT
// data.
func newEarlyLink(st *quic.Stream, conn *quic.Conn) *earlyLink {
	rctx, rcancel := context.WithCancel(context.Background())
	return &earlyLink{
		st:            st,
		conn:          conn,
		recoverCtx:    rctx,
		recoverCancel: rcancel,
		settled:       make(chan struct{}),
	}
}

func (l *earlyLink) markSettled() {
	l.settleOnce.Do(func() { close(l.settled) })
}

func (l *earlyLink) settledCh() <-chan struct{} {
	return l.settled
}

// read returns the peer's bytes, recovering a rejected 0-RTT attempt
// transparently: on the reset it reopens the stream and retries, replaying the
// bytes already written (see recoverOrWait).
func (l *earlyLink) read(b []byte) (int, error) {
	l.mu.Lock()
	st := l.st
	l.mu.Unlock()
	for {
		n, err := st.Read(b)
		if err == nil {
			l.mu.Lock()
			if l.st == st {
				l.done = true
				l.wbuf = nil
				l.markSettled()
			}
			l.mu.Unlock()
			return n, nil
		}
		if !errors.Is(err, quic.Err0RTTRejected) {
			return n, err
		}
		newSt, rerr := l.recoverOrWait(st)
		if rerr != nil {
			if errors.Is(rerr, errEarlyAlreadyDone) {
				// No rejection was possible: this is a real stream failure.
				return n, err
			}
			return 0, rerr
		}
		st = newSt
	}
}

// write sends bytes, buffering them only while a rejection could still drop
// them. A rejected write is replayed on the recovered stream.
func (l *earlyLink) write(b []byte) (int, error) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return 0, net.ErrClosed
	}
	st := l.st
	if !l.done {
		l.wbuf = append(l.wbuf, b...)
	}
	l.mu.Unlock()
	n, err := st.Write(b)
	if err == nil {
		return n, nil
	}
	if !errors.Is(err, quic.Err0RTTRejected) {
		return n, err
	}
	_, rerr := l.recoverOrWait(st)
	if rerr != nil {
		if errors.Is(rerr, errEarlyAlreadyDone) {
			// Another goroutine recovered and replayed the buffer, which held b.
			return len(b), nil
		}
		return 0, rerr
	}
	return len(b), nil
}

// recoverOrWait coordinates 1-RTT fallback recovery so only one goroutine runs
// NextConnection / OpenStreamSync / replay (without holding l.mu), while any
// concurrent caller waits on l.recovering.
func (l *earlyLink) recoverOrWait(failedSt *quic.Stream) (*quic.Stream, error) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, net.ErrClosed
	}
	if l.st != failedSt {
		st := l.st
		l.mu.Unlock()
		return st, nil
	}
	if l.done {
		l.mu.Unlock()
		return nil, errEarlyAlreadyDone
	}
	if ch := l.recovering; ch != nil {
		l.mu.Unlock()
		<-ch
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			return nil, net.ErrClosed
		}
		if l.st != failedSt {
			st := l.st
			l.mu.Unlock()
			return st, nil
		}
		err := l.recoverErr
		l.mu.Unlock()
		if err == nil {
			err = errEarlyAlreadyDone
		}
		return nil, err
	}

	ch := make(chan struct{})
	l.recovering = ch
	l.recoverErr = nil
	origConn := l.conn
	rctx := l.recoverCtx
	l.mu.Unlock()

	newSt, rerr := l.runRecovery(rctx, origConn)

	l.mu.Lock()
	l.recoverErr = rerr
	l.recovering = nil
	l.recoveringSt = nil
	l.recoveringConn = nil
	close(ch)
	l.mu.Unlock()
	return newSt, rerr
}

// runRecovery opens the 1-RTT fallback stream and replays l.wbuf without
// holding l.mu across blocking QUIC calls. Concurrent write() calls that append
// to l.wbuf while replay is in flight are drained in a loop before installing
// the recovered stream under l.mu.
func (l *earlyLink) runRecovery(rctx context.Context, origConn *quic.Conn) (*quic.Stream, error) {
	ctx, cancel := context.WithTimeout(rctx, earlyRedialTimeout)
	defer cancel()

	conn, err := origConn.NextConnection(ctx)
	if err != nil {
		return nil, err
	}

	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		if conn != origConn {
			_ = conn.CloseWithError(0, "")
		}
		return nil, net.ErrClosed
	}
	l.recoveringConn = conn
	l.mu.Unlock()

	newSt, err := conn.OpenStreamSync(ctx)
	if err != nil {
		if conn != origConn {
			_ = conn.CloseWithError(0, "")
		}
		return nil, err
	}

	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		newSt.CancelRead(0)
		_ = newSt.Close()
		if conn != origConn {
			_ = conn.CloseWithError(0, "")
		}
		return nil, net.ErrClosed
	}
	l.recoveringSt = newSt
	if !l.readDeadline.IsZero() {
		_ = newSt.SetReadDeadline(l.readDeadline)
	}
	if !l.writeDeadline.IsZero() {
		_ = newSt.SetWriteDeadline(l.writeDeadline)
	}
	replayed := 0
	for {
		if l.closed {
			l.mu.Unlock()
			newSt.CancelRead(0)
			_ = newSt.Close()
			if conn != origConn {
				_ = conn.CloseWithError(0, "")
			}
			return nil, net.ErrClosed
		}
		if replayed >= len(l.wbuf) {
			writeClosed := l.writeClosed
			l.conn, l.st, l.wbuf, l.done = conn, newSt, nil, true
			l.markSettled()
			l.mu.Unlock()
			if writeClosed {
				_ = newSt.Close()
			}
			return newSt, nil
		}
		chunk := make([]byte, len(l.wbuf)-replayed)
		copy(chunk, l.wbuf[replayed:])
		replayed = len(l.wbuf)
		l.mu.Unlock()

		if _, err := newSt.Write(chunk); err != nil {
			newSt.CancelRead(0)
			_ = newSt.Close()
			if conn != origConn {
				_ = conn.CloseWithError(0, "")
			}
			return nil, err
		}

		l.mu.Lock()
	}
}

func (l *earlyLink) setDeadline(t time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.readDeadline = t
	l.writeDeadline = t
	if l.recoveringSt != nil {
		_ = l.recoveringSt.SetDeadline(t)
	}
	return l.st.SetDeadline(t)
}

func (l *earlyLink) setReadDeadline(t time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.readDeadline = t
	if l.recoveringSt != nil {
		_ = l.recoveringSt.SetReadDeadline(t)
	}
	return l.st.SetReadDeadline(t)
}

func (l *earlyLink) setWriteDeadline(t time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.writeDeadline = t
	if l.recoveringSt != nil {
		_ = l.recoveringSt.SetWriteDeadline(t)
	}
	return l.st.SetWriteDeadline(t)
}

func (l *earlyLink) closeWrite() error {
	l.mu.Lock()
	l.writeClosed = true
	st := l.st
	l.mu.Unlock()
	return st.Close()
}

func (l *earlyLink) close() error {
	l.mu.Lock()
	l.closed = true
	cancel := l.recoverCancel
	st := l.st
	conn := l.conn
	recSt := l.recoveringSt
	recConn := l.recoveringConn
	l.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if recSt != nil && recSt != st {
		recSt.CancelRead(0)
		_ = recSt.SetWriteDeadline(time.Now())
		_ = recSt.Close()
	}
	if recConn != nil && recConn != conn {
		_ = recConn.CloseWithError(0, "")
	}
	return closeQUICStreamAndConn(st, conn)
}
