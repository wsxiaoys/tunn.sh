package dial

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
)

// earlyRedialTimeout bounds the 1-RTT fallback a rejected 0-RTT attempt
// triggers: quic.Conn.NextConnection waits for the (already in flight)
// handshake, then a fresh stream is opened on it.
const earlyRedialTimeout = 5 * time.Second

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
	// settled is closed once done becomes true (first read succeeded or 1-RTT
	// recovery completed), so a 0-RTT handshake watchdog knows the link is live
	// even if 0-RTT was rejected and replaced via NextConnection.
	settled    chan struct{}
	settleOnce sync.Once
	// deadline is the last stream deadline the caller set, re-applied to the
	// recovered stream so a bounded read stays bounded across a rejection.
	deadline time.Time
}

// newEarlyLink wraps a freshly opened direct stream that may have carried 0-RTT
// data.
func newEarlyLink(st *quic.Stream, conn *quic.Conn) *earlyLink {
	return &earlyLink{st: st, conn: conn, settled: make(chan struct{})}
}

func (l *earlyLink) markSettled() {
	l.settleOnce.Do(func() { close(l.settled) })
}

func (l *earlyLink) settledCh() <-chan struct{} {
	return l.settled
}

// read returns the peer's bytes, recovering a rejected 0-RTT attempt
// transparently: on the reset it reopens the stream and retries, replaying the
// bytes already written (see recoverLocked).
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
		l.mu.Lock()
		switch {
		case l.done:
			// No rejection was possible: this is a real stream failure.
			l.mu.Unlock()
			return n, err
		case l.st != st:
			// Another reader recovered first: retry on the live stream.
			st = l.st
			l.mu.Unlock()
			continue
		}
		rerr := l.recoverLocked()
		if rerr == nil {
			st = l.st
		}
		l.mu.Unlock()
		if rerr != nil {
			return 0, rerr
		}
	}
}

// write sends bytes, buffering them only while a rejection could still drop
// them. A rejected write is replayed on the recovered stream.
func (l *earlyLink) write(b []byte) (int, error) {
	l.mu.Lock()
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
	l.mu.Lock()
	switch {
	case l.done:
		// Another goroutine recovered and replayed the buffer, which held b.
		l.mu.Unlock()
		return len(b), nil
	case l.st != st:
		// Another goroutine recovered first; its replay already carried b,
		// which was in wbuf before the lock was released for st.Write.
		l.mu.Unlock()
		return len(b), nil
	}
	rerr := l.recoverLocked()
	l.mu.Unlock()
	if rerr != nil {
		return 0, rerr
	}
	return len(b), nil
}

// recoverLocked replaces the reset early stream with a fresh one on the 1-RTT
// fallback connection and replays everything written in 0-RTT. l.mu is held.
func (l *earlyLink) recoverLocked() error {
	ctx, cancel := context.WithTimeout(context.Background(), earlyRedialTimeout)
	defer cancel()
	conn, err := l.conn.NextConnection(ctx)
	if err != nil {
		return err
	}
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		return err
	}
	if len(l.wbuf) > 0 {
		if _, err := st.Write(l.wbuf); err != nil {
			return err
		}
	}
	if !l.deadline.IsZero() {
		_ = st.SetDeadline(l.deadline)
	}
	l.conn, l.st, l.wbuf, l.done = conn, st, nil, true
	l.markSettled()
	return nil
}

func (l *earlyLink) setDeadline(t time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.deadline = t
	return l.st.SetDeadline(t)
}

func (l *earlyLink) closeWrite() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.st.Close()
}

func (l *earlyLink) close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.st.CancelRead(0)
	err := l.st.Close()
	_ = l.conn.CloseWithError(0, "")
	return err
}
