package interedge

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/netwin/yamuxcfg"
)

// listen starts edge id's listener on a free loopback port.
func listen(t *testing.T, id string) *Listener {
	t.Helper()
	l, err := Listen(freeAddr(t), id, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

// freeAddr is a loopback address with a port nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-timer.C:
			if cond() {
				return
			}
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// The listener binds exactly the address it is given; loopback is allowed.
// A wildcard host or a missing/zero port is refused before binding.
func TestCheckAddr(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"127.0.0.1:7443", "[::1]:7443", "[fdaa:0:1::2]:7443", "edge.internal:7443"} {
		if err := CheckAddr(ok); err != nil {
			t.Errorf("CheckAddr(%q) = %v; want ok", ok, err)
		}
	}
	for _, bad := range []string{":7443", "0.0.0.0:7443", "[::]:7443", "[0:0:0:0:0:0:0:0]:7443",
		"127.0.0.1", "127.0.0.1:0", "127.0.0.1:http", ""} {
		if err := CheckAddr(bad); err == nil {
			t.Errorf("CheckAddr(%q) = nil; want an error", bad)
		}
	}
	if _, err := Listen("0.0.0.0:7443", "a", nil); err == nil || !strings.Contains(err.Error(), "wildcard") {
		t.Fatalf("Listen on a wildcard: err = %v; want refused", err)
	}
}

// interfaceAddrs fakes net.InterfaceAddrs with the given CIDRs, so the
// auto rule is tested without the test host's own interfaces.
func interfaceAddrs(t *testing.T, cidrs ...string) func() ([]net.Addr, error) {
	t.Helper()
	var addrs []net.Addr
	for _, c := range cidrs {
		ip, n, err := net.ParseCIDR(c)
		if err != nil {
			t.Fatal(err)
		}
		n.IP = ip
		addrs = append(addrs, n)
	}
	return func() ([]net.Addr, error) { return addrs, nil }
}

// An explicit address is returned unchanged; auto never enumerates.
func TestResolveAddrExplicitVerbatim(t *testing.T) {
	t.Parallel()
	unused := func() ([]net.Addr, error) { t.Fatal("enumerated interfaces"); return nil, nil }
	for _, addr := range []string{"", "127.0.0.1:7443", "edge.internal:7443", "0.0.0.0:7443"} {
		if got, err := ResolveAddr(addr, unused); err != nil || got != addr {
			t.Errorf("ResolveAddr(%q) = %q, %v; want it verbatim", addr, got, err)
		}
	}
}

// auto on a representative interface set: two container-local IPv4s, one
// ULA, a link-local and loopback. The ULA is used.
func TestResolveAddrAutoSingleULA(t *testing.T) {
	t.Parallel()
	got, err := ResolveAddr(Auto, interfaceAddrs(t,
		"127.0.0.1/8", "::1/128",
		"10.1.2.3/29", "10.1.2.4/29",
		"fd00:abcd::5/112",
		"fe80::1:2ff:fe03:405/64"))
	if want := "[fd00:abcd::5]:7443"; err != nil || got != want {
		t.Fatalf("ResolveAddr(auto) = %q, %v; want %q", got, err, want)
	}
	if err := CheckAddr(got); err != nil {
		t.Fatalf("CheckAddr(%q) = %v", got, err)
	}
}

// auto refuses rather than guesses: no ULA, two ULAs, or an IPv4-only host
// stop it, and the message names the explicit form.
func TestResolveAddrAutoRefused(t *testing.T) {
	t.Parallel()
	for name, cidrs := range map[string][]string{
		"zero ULA":  {"::1/128", "fe80::1/64", "2001:db8::1/64"},
		"two ULAs":  {"fdaa:0:1::2/112", "fd00:abcd::5/64"},
		"IPv4 only": {"127.0.0.1/8", "10.0.0.5/24", "172.16.0.9/24"},
	} {
		got, err := ResolveAddr(Auto, interfaceAddrs(t, cidrs...))
		if err == nil || !strings.Contains(err.Error(), "--edge-addr HOST:PORT") {
			t.Errorf("%s: ResolveAddr(auto) = %q, %v; want refused naming the explicit form", name, got, err)
		}
	}
	if _, err := ResolveAddr(Auto, func() ([]net.Addr, error) { return nil, errors.New("boom") }); err == nil {
		t.Error("ResolveAddr(auto) with a failing enumeration: want an error")
	}
}

func TestListenBindsGivenAddress(t *testing.T) {
	t.Parallel()
	addr := freeAddr(t)
	l, err := Listen(addr, "a", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if got := l.Addr().String(); got != addr {
		t.Fatalf("bound %s; want %s", got, addr)
	}
}

// A dialer and a listener complete the hello: each learns the other's edge
// id, the yamux session works, and later uses reuse the pooled session.
func TestPoolDialsAndReuses(t *testing.T) {
	t.Parallel()
	l := listen(t, "b")
	p := NewPool("a")
	defer p.Close()
	addr := l.Addr().String()

	s1, err := p.Session(context.Background(), addr)
	if err != nil {
		t.Fatal(err)
	}
	if s1.Edge != "b" {
		t.Fatalf("peer edge = %q; want b", s1.Edge)
	}
	if _, err := s1.Ping(); err != nil {
		t.Fatalf("ping over the inter-edge session: %v", err)
	}
	s2, err := p.Session(context.Background(), addr)
	if err != nil {
		t.Fatal(err)
	}
	if s2 != s1 {
		t.Fatal("second use dialed a new session; want the pooled one")
	}
	if n := l.Accepted(); n != 1 {
		t.Fatalf("listener accepted %d sessions; want 1", n)
	}
}

// An unknown hello version is refused: the listener closes the connection
// without answering.
func TestListenerRefusesUnknownVersion(t *testing.T) {
	t.Parallel()
	l := listen(t, "b")
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := writeHello(c, hello{Version: Version + 1, Edge: "a"}); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if b, err := io.ReadAll(c); err != nil || len(b) != 0 {
		t.Fatalf("listener answered %q (err %v); want the connection closed", b, err)
	}
	if n := l.Accepted(); n != 0 {
		t.Fatalf("listener accepted %d sessions; want 0", n)
	}
}

// The dialer refuses a peer answering with an unknown version.
func TestPoolRefusesUnknownVersion(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = readHello(bufio.NewReader(c))
		_ = writeHello(c, hello{Version: Version + 1, Edge: "b"})
		_, _ = io.Copy(io.Discard, c)
	}()
	_, err = NewPool("a").Session(context.Background(), ln.Addr().String())
	if err == nil || !strings.Contains(err.Error(), "unsupported version") {
		t.Fatalf("err = %v; want an unsupported version", err)
	}
}

// A dropped peer is redialed: once its session ends, the next use dials a
// new one instead of handing out the dead session.
func TestPoolRedialsDroppedPeer(t *testing.T) {
	t.Parallel()
	addr := freeAddr(t)
	l, err := Listen(addr, "b", nil)
	if err != nil {
		t.Fatal(err)
	}
	p := NewPool("a")
	defer p.Close()
	s1, err := p.Session(context.Background(), addr)
	if err != nil {
		t.Fatal(err)
	}
	dropPeer(l) // the peer goes away
	waitFor(t, "pooled session closed", s1.IsClosed)

	l2, err := Listen(addr, "b2", nil) // and comes back
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	s2, err := p.Session(context.Background(), addr)
	if err != nil {
		t.Fatal(err)
	}
	if s2 == s1 || s2.IsClosed() || s2.Edge != "b2" {
		t.Fatalf("got session %p (edge %q, closed %v); want a new session to b2", s2, s2.Edge, s2.IsClosed())
	}
	if _, err := s2.Ping(); err != nil {
		t.Fatal(err)
	}
}

// A peer whose session is gone and which has been idle past peerIdleTTL is
// dropped from the pool, so a rolling redeploy — a new peer address each time
// — does not grow the map forever. A live session is kept regardless of how
// long ago it was last used.
func TestPoolPrunesStalePeers(t *testing.T) {
	t.Parallel()
	live := listen(t, "b")
	p := NewPool("a")
	defer p.Close()
	liveAddr := live.Addr().String()
	if _, err := p.Session(context.Background(), liveAddr); err != nil {
		t.Fatal(err)
	}

	deadAddr := freeAddr(t)
	dl, err := Listen(deadAddr, "c", nil)
	if err != nil {
		t.Fatal(err)
	}
	dsess, err := p.Session(context.Background(), deadAddr)
	if err != nil {
		t.Fatal(err)
	}
	dropPeer(dl) // the peer goes away, its session with it
	waitFor(t, "dead peer session closed", dsess.IsClosed)

	// Backdate both entries well past the TTL: the dead one must be pruned,
	// the live one kept (it has a session, not merely recent use).
	p.mu.Lock()
	old := time.Now().Add(-2 * peerIdleTTL)
	for _, addr := range []string{liveAddr, deadAddr} {
		p.peers[addr].mu.Lock()
		p.peers[addr].lastUsed = old
		p.peers[addr].mu.Unlock()
	}
	p.mu.Unlock()

	if _, err := p.Session(context.Background(), liveAddr); err != nil { // any Session call prunes
		t.Fatal(err)
	}
	p.mu.Lock()
	_, deadThere := p.peers[deadAddr]
	_, liveThere := p.peers[liveAddr]
	n := len(p.peers)
	p.mu.Unlock()
	if deadThere {
		t.Errorf("stale peer %s not pruned (peers=%d)", deadAddr, n)
	}
	if !liveThere {
		t.Errorf("live peer %s was pruned", liveAddr)
	}
}

// A peer that cannot be dialed is backed off: the next use fails at once
// without dialing, and the pause grows per failure up to a ceiling.
func TestPoolBacksOffFailedPeer(t *testing.T) {
	t.Parallel()
	addr := freeAddr(t) // nothing listens
	p := NewPool("a")
	if _, err := p.Session(context.Background(), addr); err == nil || errors.Is(err, ErrBackoff) {
		t.Fatalf("first dial: err = %v; want a dial error", err)
	}
	if _, err := p.Session(context.Background(), addr); !errors.Is(err, ErrBackoff) {
		t.Fatalf("immediate retry: err = %v; want ErrBackoff", err)
	}
	if backoff(1) != backoffMin || backoff(2) != 2*backoffMin || backoff(100) != backoffMax {
		t.Fatalf("backoff = %v, %v, %v", backoff(1), backoff(2), backoff(100))
	}
}

// Bytes the dialer sends right after its hello reach the yamux session, not
// the hello reader's buffer.
func TestHelloKeepsFollowingBytes(t *testing.T) {
	t.Parallel()
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	go func() {
		_ = writeHello(a, hello{Version: Version, Edge: "a"})
		_, _ = a.Write([]byte("yamux"))
	}()
	r := bufio.NewReaderSize(b, maxHello)
	if h, err := readHello(r); err != nil || h.Edge != "a" {
		t.Fatalf("hello = %+v, %v", h, err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(bufConn{Conn: b, r: r}, buf); err != nil || string(buf) != "yamux" {
		t.Fatalf("read %q, %v", buf, err)
	}
}

// dropPeer stops l as a dying edge does: no listener and no peer session.
// Close alone leaves the established sessions up (a draining edge).
func dropPeer(l *Listener) {
	_ = l.Close()
	l.CloseSessions()
}

// Close stops accepting but keeps the established peer sessions, so a
// draining edge's splices keep relaying: the pooled session still works, a
// new dial is refused.
func TestListenerCloseKeepsSessions(t *testing.T) {
	t.Parallel()
	l := listen(t, "b")
	p := NewPool("a")
	defer p.Close()
	addr := l.Addr().String()
	s, err := p.Session(context.Background(), addr)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ping(); err != nil || s.IsClosed() {
		t.Fatalf("established session after Close: ping %v, closed %v; want it up", err, s.IsClosed())
	}
	if _, err := NewPool("c").Session(context.Background(), addr); err == nil {
		t.Fatal("new peer dial after Close succeeded; want it refused")
	}
	dropPeer(l)
}

// A peer dial whose handshake is in flight when Close runs must not leave the
// dialer holding a session the listener then tears down. The dialer treats its
// session as established the moment its dial returns, so the listener must
// either refuse the dial before answering the hello, or keep the session. This
// was the TestListenerCloseKeepsSessions flake: the listener answered the
// hello before deciding, then refused a session the dialer already held.
func TestListenerCloseRefusesInFlightDial(t *testing.T) {
	t.Parallel()
	l := listen(t, "b")
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	// The connection was accepted, but Close lands before its handshake
	// finishes; drive serveConn on a pipe as it would on the accepted conn.
	srv, cli := net.Pipe()
	defer srv.Close()
	defer cli.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.serveConn(srv)
	}()
	_ = cli.SetDeadline(time.Now().Add(2 * time.Second))
	if err := writeHello(cli, hello{Version: Version, Edge: "a"}); err != nil {
		t.Fatalf("hello: %v", err)
	}
	r := bufio.NewReaderSize(cli, maxHello)
	if _, err := readHello(r); err != nil {
		// Refused outright: the dialer gets no session. Fine.
		_ = cli.Close()
		<-done
		return
	}
	// The listener answered the hello, so the session it implied must stay up.
	sess, err := yamux.Client(bufConn{Conn: cli, r: r}, yamuxcfg.Config())
	if err != nil {
		t.Fatalf("session after answered hello: %v", err)
	}
	if _, err := sess.Ping(); err != nil || sess.IsClosed() {
		t.Fatalf("listener answered the hello, then dropped the session: ping %v, closed %v; want it kept", err, sess.IsClosed())
	}
	if n := l.Accepted(); n != 1 {
		t.Fatalf("listener accepted %d sessions; want 1", n)
	}
	_ = cli.Close() // end the session; serveConn's accept loop returns
	<-done
}

// WriteResult and ReadResult round-trip every defined Result* constant,
// including ResultTooManyStreams, and reject unknown values.
func TestSpliceResultRoundTrip(t *testing.T) {
	t.Parallel()
	for _, want := range []string{
		ResultOK,
		ResultOffline,
		ResultUnsupported,
		ResultDenied,
		ResultUnavailable,
		ResultTooManyStreams,
	} {
		var buf strings.Builder
		if err := WriteResult(&buf, want); err != nil {
			t.Fatalf("WriteResult(%q): %v", want, err)
		}
		got, err := ReadResult(strings.NewReader(buf.String()))
		if err != nil || got != want {
			t.Fatalf("ReadResult(%q) = %q, %v; want %q, nil", want, got, err, want)
		}
	}
	if _, err := ReadResult(strings.NewReader("bogus\n")); err == nil {
		t.Fatal("ReadResult(bogus) = nil; want error")
	}
}

func TestListenerCloseSessionsDropsPeers(t *testing.T) {
	t.Parallel()
	l := listen(t, "b")
	p := NewPool("a")
	defer p.Close()
	addr := l.Addr().String()
	s, err := p.Session(context.Background(), addr)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if s.IsClosed() {
		t.Fatal("session closed on Listener.Close(); expected it to stay up until CloseSessions")
	}
	l.CloseSessions()
	waitFor(t, "peer session closed after CloseSessions", func() bool { return s.IsClosed() })
}

func TestPoolRejectsSessionAfterClose(t *testing.T) {
	t.Parallel()
	l := listen(t, "b")
	p := NewPool("a")
	addr := l.Addr().String()

	s1, err := p.Session(context.Background(), addr)
	if err != nil {
		t.Fatal(err)
	}
	p.Close()
	if !s1.IsClosed() {
		t.Fatal("s1 still open after Pool.Close")
	}
	if s2, err := p.Session(context.Background(), addr); err == nil {
		_ = s2.Close()
		t.Fatal("Pool.Session succeeded after Pool.Close; want error")
	}
}
