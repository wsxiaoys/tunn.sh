package interedge

import (
	"bufio"
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/netwin/yamuxcfg"
)

// A peer whose very first dial fails must still be prunable: Session records
// lastUsed on a failed dial too, so once the backoff has expired and
// peerIdleTTL has passed without another attempt, prune drops the dead entry.
// Before the fix lastUsed stayed zero, prune's !IsZero() guard never held, and
// a dead address — an edge redeployed at a new 6PN address before anything
// ever dialed the old one — leaked in the pool forever.
//
// A peer still in backoff keeps its entry (its pause must not be reset), so
// the same prune pass must leave it alone.
func TestPoolPrunesPeerWhoseFirstDialFailed(t *testing.T) {
	t.Parallel()
	dead := freeAddr(t) // nothing listens: the first dial fails
	p := NewPool("a")
	defer p.Close()
	if _, err := p.Session(context.Background(), dead); err == nil || errors.Is(err, ErrBackoff) {
		t.Fatalf("first dial to a dead address: err = %v; want a dial error", err)
	}

	backing := freeAddr(t) // a second dead peer, still in backoff at prune time
	if _, err := p.Session(context.Background(), backing); err == nil || errors.Is(err, ErrBackoff) {
		t.Fatalf("first dial to a dead address: err = %v; want a dial error", err)
	}

	// Prune well past both peers' lastUsed and their (short) backoff, but hold
	// the second peer in backoff and backdate its lastUsed so that only the
	// backoff guard can save it.
	future := time.Now().Add(2 * peerIdleTTL)
	p.mu.Lock()
	back := p.peers[backing]
	p.mu.Unlock()
	back.mu.Lock()
	back.lastUsed = future.Add(-2 * peerIdleTTL) // idle well past the TTL
	back.retryAt = future.Add(time.Minute)       // ...but still backing off
	back.mu.Unlock()

	p.prune(future)

	p.mu.Lock()
	_, deadThere := p.peers[dead]
	_, backThere := p.peers[backing]
	n := len(p.peers)
	p.mu.Unlock()
	if deadThere {
		t.Errorf("peer %s whose first dial failed was not pruned after backoff + TTL (peers=%d)", dead, n)
	}
	if !backThere {
		t.Errorf("peer %s still in backoff was pruned; want its entry kept", backing)
	}
}

// A stalled dial to peer A holds peer A's mutex while waiting for TCP/hello.
// Pool.prune runs under p.mu on every Session call, so it must skip busy peers
// (TryLock) rather than blocking on peer A and stalling healthy peer B.
func TestPoolHungDialDoesNotBlockHealthyPeer(t *testing.T) {
	t.Parallel()

	// Peer A accepts TCP but never answers the inter-edge hello, keeping
	// peer A's mutex held until we close the accepted connection.
	hungLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer hungLn.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := hungLn.Accept()
		if err == nil {
			accepted <- c
		}
	}()

	// Healthy peer B answers immediately.
	healthy := listen(t, "b")

	p := NewPool("a")
	defer p.Close()

	dialDone := make(chan struct{})
	go func() {
		defer close(dialDone)
		_, _ = p.Session(context.Background(), hungLn.Addr().String())
	}()

	var hungConn net.Conn
	select {
	case hungConn = <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pool to connect to hung peer A")
	}
	defer func() {
		_ = hungConn.Close()
		<-dialDone
	}()

	// While peer A is stalled inside readHello (holding its pr.mu), dialing
	// healthy peer B must succeed immediately without waiting on peer A.
	type res struct {
		sess *Session
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		s, err := p.Session(context.Background(), healthy.Addr().String())
		ch <- res{s, err}
	}()

	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("Session(healthy) failed while peer A hung: %v", r.err)
		}
		if r.sess.Edge != "b" {
			t.Fatalf("Session(healthy).Edge = %q, want %q", r.sess.Edge, "b")
		}
	case <-time.After(time.Second):
		t.Fatal("Session(healthy) blocked on hung dial to peer A")
	}
}

func TestPoolSessionHonorsCallerContextCancel(t *testing.T) {
	t.Parallel()
	hungLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer hungLn.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := hungLn.Accept(); err == nil {
			accepted <- c
		}
	}()

	p := NewPool("a")
	defer p.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = p.Session(ctx, hungLn.Addr().String())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Session with short ctx: err = %v, want context.DeadlineExceeded", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Session took %v after ctx deadline, want < 1s", d)
	}

	select {
	case c := <-accepted:
		_ = c.Close()
	case <-time.After(time.Second):
	}
}

func TestPoolCloseDoesNotBlockBehindStuckDial(t *testing.T) {
	t.Parallel()
	hungLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer hungLn.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := hungLn.Accept(); err == nil {
			accepted <- c
		}
	}()

	p := NewPool("a")
	dialErr := make(chan error, 1)
	go func() {
		_, err := p.Session(context.Background(), hungLn.Addr().String())
		dialErr <- err
	}()

	var hungConn net.Conn
	select {
	case hungConn = <-accepted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pool to connect to hung peer")
	}
	defer hungConn.Close()

	closeDone := make(chan struct{})
	start := time.Now()
	go func() {
		p.Close()
		close(closeDone)
	}()

	select {
	case <-closeDone:
		if d := time.Since(start); d > time.Second {
			t.Fatalf("Pool.Close blocked %v behind stuck dial, want < 1s", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Pool.Close blocked behind stuck dial")
	}

	select {
	case err := <-dialErr:
		if err == nil {
			t.Fatal("Session succeeded after Pool.Close, want error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight Session did not unblock after Pool.Close")
	}
}

func TestPoolCloseRacesWithRunDialDoesNotLeakSession(t *testing.T) {
	t.Parallel()
	// Stress the TOCTOU window where runDial finishes dialing just as Pool.Close
	// marks peers closed. Every completed session must be closed and never
	// stored on pr.sess after Pool.Close returns.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var srvMu sync.Mutex
	var srvSessions []*yamux.Session
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				r := bufio.NewReaderSize(c, maxHello)
				if _, err := readHello(r); err != nil {
					_ = c.Close()
					return
				}
				if err := writeHello(c, hello{Version: Version, Edge: "b"}); err != nil {
					_ = c.Close()
					return
				}
				sess, err := yamux.Server(bufConn{Conn: c, r: r}, yamuxcfg.Config())
				if err != nil {
					_ = c.Close()
					return
				}
				srvMu.Lock()
				srvSessions = append(srvSessions, sess)
				srvMu.Unlock()
			}(c)
		}
	}()
	t.Cleanup(func() {
		srvMu.Lock()
		for _, s := range srvSessions {
			_ = s.Close()
		}
		srvMu.Unlock()
	})

	addr := ln.Addr().String()
	for i := 0; i < 40; i++ {
		p := NewPool("a")
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = p.Session(context.Background(), addr)
		}()
		// Close immediately to race with runDial across TCP connect, hello, and pr.mu lock.
		p.Close()
		wg.Wait()

		// Wait for any in-flight runDial goroutine to finish, then assert no live
		// session remains stored in p.peers.
		p.mu.Lock()
		pr := p.peers[addr]
		p.mu.Unlock()
		if pr != nil {
			pr.mu.Lock()
			call := pr.dialing
			pr.mu.Unlock()
			if call != nil {
				<-call.done
			}
			pr.mu.Lock()
			sess := pr.sess
			closed := pr.closed
			pr.mu.Unlock()
			if !closed {
				t.Fatalf("iter %d: peer not marked closed after Pool.Close", i)
			}
			if sess != nil && !sess.IsClosed() {
				_ = sess.Close()
				t.Fatalf("iter %d: Pool.Close leaked live session on peer after runDial race", i)
			}
		}
	}
}

// Proves ControlSession returns a single dedicated session completely isolated
// from the DefaultDataStripes striped DataSession pool, and that Pool.Close
// closes both control and data sessions.
func TestPoolControlAndDataSessionsIsolated(t *testing.T) {
	t.Parallel()
	ln := listen(t, "b")
	addr := ln.Addr().String()
	p := NewPool("a")
	defer p.Close()

	ctrl1, err := p.ControlSession(context.Background(), addr)
	if err != nil {
		t.Fatalf("ControlSession 1: %v", err)
	}
	ctrl2, err := p.ControlSession(context.Background(), addr)
	if err != nil {
		t.Fatalf("ControlSession 2: %v", err)
	}
	if ctrl1 != ctrl2 {
		t.Fatal("ControlSession did not reuse the dedicated control session")
	}

	dataSessions := make([]*Session, DefaultDataStripes)
	seen := map[*Session]bool{ctrl1: true}
	for i := range DefaultDataStripes {
		ds, err := p.DataSession(context.Background(), addr)
		if err != nil {
			t.Fatalf("DataSession %d: %v", i, err)
		}
		if seen[ds] {
			t.Fatalf("DataSession %d collided with control or another stripe", i)
		}
		seen[ds] = true
		dataSessions[i] = ds
	}
	// Wrapping around reuses stripe 0.
	dsWrap, err := p.DataSession(context.Background(), addr)
	if err != nil {
		t.Fatalf("DataSession wrap: %v", err)
	}
	if dsWrap != dataSessions[0] {
		t.Fatal("DataSession wrap did not reuse stripe 0")
	}
	if got := ln.Accepted(); got != 1+DefaultDataStripes {
		t.Fatalf("listener accepted %d sessions, want %d (1 control + %d data)", got, 1+DefaultDataStripes, DefaultDataStripes)
	}

	p.Close()
	if !ctrl1.IsClosed() {
		t.Fatal("Pool.Close did not close control session")
	}
	for i, ds := range dataSessions {
		if !ds.IsClosed() {
			t.Fatalf("Pool.Close did not close data session stripe %d", i)
		}
	}
}
