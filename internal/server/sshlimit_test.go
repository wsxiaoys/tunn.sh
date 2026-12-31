package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/ssh"
	"github.com/hashicorp/yamux"
	proxyproto "github.com/pires/go-proxyproto"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/time/rate"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/x/link"
)

// ── Synthetic listener/conn/clock helpers for deterministic limiter tests ──

type stubAddr string

func (a stubAddr) Network() string { return "tcp" }
func (a stubAddr) String() string  { return string(a) }

// stubConn is a net.Conn with a custom RemoteAddr and a close counter. When
// wrapping a real Conn (e.g. net.Pipe), Close forwards to it; otherwise Close
// is a no-op.
type stubConn struct {
	net.Conn
	remote net.Addr
	closed atomic.Int32
}

func newStubConn(remote net.Addr) *stubConn {
	return &stubConn{remote: remote}
}

func newPipeAddrConn(t *testing.T, ip string, port int) (srv *stubConn, cli net.Conn) {
	t.Helper()
	s, c := net.Pipe()
	t.Cleanup(func() {
		_ = c.Close()
		_ = s.Close()
	})
	return &stubConn{Conn: s, remote: tcpAddr(ip, port)}, c
}

func (c *stubConn) RemoteAddr() net.Addr { return c.remote }
func (c *stubConn) Close() error {
	c.closed.Add(1)
	if c.Conn != nil {
		return c.Conn.Close()
	}
	return nil
}

type stubListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newStubListener() *stubListener {
	return &stubListener{ch: make(chan net.Conn, 64), closed: make(chan struct{})}
}

func (l *stubListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *stubListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *stubListener) Addr() net.Addr { return stubAddr("127.0.0.1:22") }

func newTestClock() (now func() time.Time, advance func(time.Duration)) {
	cur := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	return func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return cur
		}, func(d time.Duration) {
			mu.Lock()
			cur = cur.Add(d)
			mu.Unlock()
		}
}

// ── 1. HandshakeTimeout & IP Bucketing ─────────────────────────────────────

func TestSSHHandshakeTimeout(t *testing.T) {
	t.Parallel()
	s := newSSHTestServer(t, Config{})
	if s.SSH.HandshakeTimeout != 15*time.Second {
		t.Fatalf("default HandshakeTimeout = %v, want 15s", s.SSH.HandshakeTimeout)
	}
	s.SSH.HandshakeTimeout = 80 * time.Millisecond
	ln := listenSSHTest(t, s, true)

	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("net.Dial: %v", err)
	}
	defer conn.Close()

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	start := time.Now()
	buf := make([]byte, 256)
	for {
		if _, err := conn.Read(buf); err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				t.Fatalf("client read timed out before server closed stalled handshake")
			}
			break
		}
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("stalled handshake closed after %v, want < 1.5s", elapsed)
	}
}

func TestIPBucket(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		addr         net.Addr
		wantPrefix   string
		wantLoopback bool
		wantOK       bool
	}{
		{"ipv4", tcpAddr("203.0.113.1", 12345), "203.0.113.1/32", false, true},
		{"ipv4_mapped_v6", tcpAddr("::ffff:203.0.113.1", 12345), "203.0.113.1/32", false, true},
		{"ipv6_64", tcpAddr("2001:db8:1:2::abcd", 12345), "2001:db8:1:2::/64", false, true},
		{"ipv6_zone", &net.TCPAddr{IP: net.ParseIP("fe80::1234"), Port: 22, Zone: "eth0"}, "fe80::/64", false, true},
		{"ipv4_loopback", tcpAddr("127.0.0.1", 54321), "127.0.0.1/32", true, true},
		{"ipv6_loopback", tcpAddr("::1", 54321), "::/64", true, true},
		{"nil_addr", nil, "", false, false},
		{"typed_nil_tcpaddr", (*net.TCPAddr)(nil), "", false, false},
		{"unparseable", stubAddr("not-an-ip"), "", false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prefix, loopback, ok := ipBucket(tc.addr)
			if ok != tc.wantOK {
				t.Fatalf("ipBucket(%v) ok = %v, want %v", tc.addr, ok, tc.wantOK)
			}
			if ok && (prefix.String() != tc.wantPrefix || loopback != tc.wantLoopback) {
				t.Fatalf("ipBucket(%v) = (%q, loopback=%v), want (%q, %v)", tc.addr, prefix, loopback, tc.wantPrefix, tc.wantLoopback)
			}
		})
	}
}

// ── 2. sshLimitListener & sshConnLimiter unit tests ────────────────────────

func TestSSHLimitListenerIPv4AndIPv6Bucketing(t *testing.T) {
	t.Parallel()
	base := newStubListener()
	lim := newSSHConnLimiter(sshConnLimitConfig{
		maxConns: 100, maxConnsPerIP: 2, ratePerIP: rate.Limit(100), burstPerIP: 100, maxEntries: 100, exemptLoopback: true,
	})
	ln := &sshLimitListener{Listener: base, limiter: lim}
	defer ln.Close()

	for _, batch := range []struct {
		name               string
		a, b, rejected, ok *stubConn
	}{
		{
			"ipv6_64",
			newStubConn(tcpAddr("2001:db8:1:2::1", 1001)),
			newStubConn(tcpAddr("2001:db8:1:2::ffff", 1002)),
			newStubConn(tcpAddr("2001:db8:1:2::42", 1003)),
			newStubConn(tcpAddr("2001:db8:1:3::1", 1004)),
		},
		{
			"ipv4_mapped",
			newStubConn(tcpAddr("203.0.113.10", 2001)),
			newStubConn(tcpAddr("::ffff:203.0.113.10", 2002)),
			newStubConn(tcpAddr("203.0.113.10", 2003)),
			newStubConn(tcpAddr("203.0.113.11", 2004)),
		},
	} {
		base.ch <- batch.a
		base.ch <- batch.b
		base.ch <- batch.rejected
		base.ch <- batch.ok

		c1, err1 := ln.Accept()
		c2, err2 := ln.Accept()
		c3, err3 := ln.Accept()
		if err1 != nil || err2 != nil || err3 != nil {
			t.Fatalf("%s Accept errs = (%v, %v, %v)", batch.name, err1, err2, err3)
		}
		if batch.rejected.closed.Load() != 1 {
			t.Fatalf("%s 3rd conn closed = %d, want 1", batch.name, batch.rejected.closed.Load())
		}
		if c3.RemoteAddr() != batch.ok.remote {
			t.Fatalf("%s c3 remote = %v, want %v", batch.name, c3.RemoteAddr(), batch.ok.remote)
		}
		_ = c1.Close()
		_ = c2.Close()
		_ = c3.Close()
	}
}

func TestSSHLimitListenerGlobalCapAndIdempotentClose(t *testing.T) {
	t.Parallel()
	base := newStubListener()
	lim := newSSHConnLimiter(sshConnLimitConfig{
		maxConns: 3, maxConnsPerIP: 8, ratePerIP: rate.Limit(100), burstPerIP: 100, maxEntries: 100, exemptLoopback: true,
	})
	ln := &sshLimitListener{Listener: base, limiter: lim}
	defer ln.Close()

	s1, s2, s3 := newStubConn(tcpAddr("203.0.113.1", 1)), newStubConn(tcpAddr("203.0.113.2", 2)), newStubConn(tcpAddr("203.0.113.3", 3))
	s4, s5 := newStubConn(tcpAddr("203.0.113.4", 4)), newStubConn(tcpAddr("203.0.113.5", 5))
	base.ch <- s1
	base.ch <- s2
	base.ch <- s3
	base.ch <- s4

	c1, _ := ln.Accept()
	c2, _ := ln.Accept()
	c3, _ := ln.Accept()

	done := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		done <- c
	}()
	waitFor(t, "s4 rejected at global cap", func() bool { return s4.closed.Load() == 1 })

	// Double close c1 must decrement global active once (3 -> 2).
	_ = c1.Close()
	_ = c1.Close()
	lim.mu.Lock()
	gotActive := lim.active
	lim.mu.Unlock()
	if gotActive != 2 {
		t.Fatalf("active after double Close = %d, want 2", gotActive)
	}

	base.ch <- s5
	c5 := <-done
	if c5 == nil || c5.RemoteAddr() != s5.remote {
		t.Fatalf("expected s5 to be accepted after slot release, got %v", c5)
	}
	_ = c2.Close()
	_ = c3.Close()
	_ = c5.Close()
	lim.mu.Lock()
	finalActive := lim.active
	lim.mu.Unlock()
	if finalActive != 0 {
		t.Fatalf("final active = %d, want 0", finalActive)
	}
}

func TestSSHLimitListenerPerIPRateLimit(t *testing.T) {
	t.Parallel()
	clock, advance := newTestClock()
	lim := newSSHConnLimiter(sshConnLimitConfig{
		maxConns: 100, maxConnsPerIP: 8, ratePerIP: rate.Limit(4), burstPerIP: 8, maxEntries: 100, exemptLoopback: true, now: clock,
	})
	ip := tcpAddr("203.0.113.20", 40000)
	for i := range 8 {
		ent, ok := lim.admitAll(ip)
		if !ok {
			t.Fatalf("burst conn %d rejected unexpectedly", i+1)
		}
		lim.release(ent)
	}
	if _, ok := lim.admitAll(ip); ok {
		t.Fatalf("9th conn at t0 should be rate-limited")
	}
	advance(250 * time.Millisecond)
	ent, ok := lim.admitAll(ip)
	if !ok {
		t.Fatalf("conn after 250ms refill should succeed")
	}
	lim.release(ent)
}

func TestSSHLimitListenerLRUEviction(t *testing.T) {
	t.Parallel()
	clock, _ := newTestClock()
	lim := newSSHConnLimiter(sshConnLimitConfig{
		maxConns: 100, maxConnsPerIP: 8, ratePerIP: rate.Limit(4), burstPerIP: 8, maxEntries: 3, exemptLoopback: true, now: clock,
	})
	ip1, ip2, ip3, ip4 := tcpAddr("203.0.113.1", 1), tcpAddr("203.0.113.2", 2), tcpAddr("203.0.113.3", 3), tcpAddr("203.0.113.4", 4)

	e1, ok := lim.admitAll(ip1)
	if !ok {
		t.Fatal("ip1")
	}
	lim.release(e1)
	e2, ok := lim.admitAll(ip2) // kept active
	if !ok {
		t.Fatal("ip2")
	}
	e3, ok := lim.admitAll(ip3)
	if !ok {
		t.Fatal("ip3")
	}
	lim.release(e3)
	// Touch ip1 so ip3 becomes LRU idle while ip2 is active and skipped.
	e1b, ok := lim.admitAll(ip1)
	if !ok {
		t.Fatal("ip1 touch")
	}
	lim.release(e1b)
	e4, ok := lim.admitAll(ip4)
	if !ok {
		t.Fatal("ip4")
	}
	lim.release(e4)

	lim.mu.Lock()
	tableLen := len(lim.entries)
	_, has1 := lim.entries[netip.MustParsePrefix("203.0.113.1/32")]
	_, has2 := lim.entries[netip.MustParsePrefix("203.0.113.2/32")]
	_, has3 := lim.entries[netip.MustParsePrefix("203.0.113.3/32")]
	_, has4 := lim.entries[netip.MustParsePrefix("203.0.113.4/32")]
	lim.mu.Unlock()
	if tableLen != 3 || !has1 || !has2 || has3 || !has4 {
		t.Fatalf("entries len=%d presence=(%v,%v,%v,%v), want 3 (true,true,false,true)", tableLen, has1, has2, has3, has4)
	}
	lim.release(e2)

	// Small-cap fallback: all entries active -> new IP does not panic or underflow.
	small := newSSHConnLimiter(sshConnLimitConfig{
		maxConns: 10, maxConnsPerIP: 2, ratePerIP: rate.Limit(4), burstPerIP: 8, maxEntries: 2, exemptLoopback: true, now: clock,
	})
	a1, ok1 := small.admitAll(ip1)
	a2, ok2 := small.admitAll(ip2)
	a3, ok3 := small.admitAll(ip3)
	if !ok1 || !ok2 || !ok3 {
		t.Fatalf("small-cap active fallback: ok = (%v, %v, %v), want all true", ok1, ok2, ok3)
	}
	small.release(a1)
	small.release(a2)
	small.release(a3)
	small.mu.Lock()
	if small.active != 0 || len(small.entries) > 2 {
		t.Fatalf("small-cap after release: active=%d entries=%d", small.active, len(small.entries))
	}
	small.mu.Unlock()
}

func TestSSHLimitListenerLoopbackExemption(t *testing.T) {
	t.Parallel()
	lim := newSSHConnLimiter(sshConnLimitConfig{
		maxConns: 32, maxConnsPerIP: 8, ratePerIP: rate.Limit(4), burstPerIP: 8, maxEntries: 100, exemptLoopback: true,
	})
	var ents []*sshIPEntry
	for _, addr := range []*net.TCPAddr{tcpAddr("127.0.0.1", 10000), tcpAddr("::1", 10001)} {
		for i := range 12 {
			ent, ok := lim.admitAll(addr)
			if !ok {
				t.Fatalf("loopback %s conn %d rejected", addr, i+1)
			}
			ents = append(ents, ent)
		}
	}
	for _, ent := range ents {
		lim.release(ent)
	}
}

// ── 3. HandleConn (:443 WebSocket) SSH limits & trackedConn labels ─────────

func startHandleConnPipe(t *testing.T, s *Server, ip string, port int) (*stubConn, net.Conn, chan struct{}) {
	t.Helper()
	srv, cli := newPipeAddrConn(t, ip, port)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.HandleConn(srv)
	}()
	t.Cleanup(func() {
		_ = cli.Close()
		<-done
	})
	return srv, cli, done
}

func TestHandleConnSSHLimitCaps(t *testing.T) {
	t.Parallel()
	ws443Labels := map[string]string{"transport": "ws443"}
	rejectedLabels := map[string]string{"reason": "sshlimit"}

	newLimited := func(t *testing.T, maxConns, maxPerIP int) (*Server, *atomic.Int32) {
		t.Helper()
		s := newSSHTestServer(t, Config{MetricsAddr: "127.0.0.1:0"})
		s.sshLimiter = newSSHConnLimiter(sshConnLimitConfig{
			maxConns: maxConns, maxConnsPerIP: maxPerIP, ratePerIP: rate.Limit(100), burstPerIP: 100, maxEntries: 100, exemptLoopback: false,
		})
		var handshakes atomic.Int32
		origCfgCb := s.SSH.ServerConfigCallback
		s.SSH.ServerConfigCallback = func(ctx ssh.Context) *gossh.ServerConfig {
			handshakes.Add(1)
			return origCfgCb(ctx)
		}
		return s, &handshakes
	}

	assertRejected := func(t *testing.T, s *Server, handshakes *atomic.Int32, ip string, port int, wantHS int32, wantActive float64) {
		t.Helper()
		srv, cli, done := startHandleConnPipe(t, s, ip, port)
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			_ = cli.Close()
			<-done
			t.Fatalf("conn from %s was not rejected promptly", ip)
		}
		if srv.closed.Load() != 1 {
			t.Fatalf("rejected conn close count = %d, want 1", srv.closed.Load())
		}
		if got := gatherMetricValue(t, s, "tunn_ssh_conn_rejected_total", rejectedLabels); got != 1 {
			t.Fatalf("sshconn_rejected{sshlimit} = %v, want 1", got)
		}
		if handshakes.Load() != wantHS {
			t.Fatalf("handshakes = %d, want %d", handshakes.Load(), wantHS)
		}
		if got := gatherMetricValue(t, s, "tunn_ssh_conns_active", ws443Labels); got != wantActive {
			t.Fatalf("ws443 active gauge = %v, want %v", got, wantActive)
		}
	}

	t.Run("global_cap", func(t *testing.T) {
		t.Parallel()
		s, handshakes := newLimited(t, 1, 8)
		_, cli1, done1 := startHandleConnPipe(t, s, "203.0.113.10", 40001)
		if got := waitMetric(t, s, "tunn_ssh_conns_active", ws443Labels, 2*time.Second, func(v float64) bool { return v == 1 }); got != 1 {
			t.Fatalf("ws443 active = %v, want 1", got)
		}
		waitFor(t, "c1 handshake", func() bool { return handshakes.Load() == 1 })

		// Different IP still rejected at global cap.
		assertRejected(t, s, handshakes, "203.0.113.11", 40002, 1, 1)

		// Closing c1 frees the slot; c3 is admitted.
		_ = cli1.Close()
		<-done1
		if got := waitMetric(t, s, "tunn_ssh_conns_active", ws443Labels, 2*time.Second, func(v float64) bool { return v == 0 }); got != 0 {
			t.Fatalf("ws443 active after c1 close = %v, want 0", got)
		}

		_, cli3, done3 := startHandleConnPipe(t, s, "203.0.113.10", 40003)
		if got := waitMetric(t, s, "tunn_ssh_conns_active", ws443Labels, 2*time.Second, func(v float64) bool { return v == 1 }); got != 1 {
			t.Fatalf("ws443 active after c3 = %v, want 1", got)
		}
		waitFor(t, "c3 handshake", func() bool { return handshakes.Load() == 2 })
		_ = cli3.Close()
		<-done3
		if got := waitMetric(t, s, "tunn_ssh_conns_active", ws443Labels, 2*time.Second, func(v float64) bool { return v == 0 }); got != 0 {
			t.Fatalf("ws443 active after c3 close = %v, want 0", got)
		}
	})

	t.Run("per_ip_cap", func(t *testing.T) {
		t.Parallel()
		s, handshakes := newLimited(t, 8, 1)
		_, cli1, done1 := startHandleConnPipe(t, s, "203.0.113.10", 41001)
		if got := waitMetric(t, s, "tunn_ssh_conns_active", ws443Labels, 2*time.Second, func(v float64) bool { return v == 1 }); got != 1 {
			t.Fatalf("ws443 active = %v, want 1", got)
		}
		waitFor(t, "c1 handshake", func() bool { return handshakes.Load() == 1 })

		// Same IP rejected.
		assertRejected(t, s, handshakes, "203.0.113.10", 41002, 1, 1)

		// Different IP admitted while c1 is active.
		_, cli3, done3 := startHandleConnPipe(t, s, "203.0.113.11", 41003)
		if got := waitMetric(t, s, "tunn_ssh_conns_active", ws443Labels, 2*time.Second, func(v float64) bool { return v == 2 }); got != 2 {
			t.Fatalf("ws443 active with c1+c3 = %v, want 2", got)
		}
		waitFor(t, "c3 handshake", func() bool { return handshakes.Load() == 2 })

		_ = cli1.Close()
		_ = cli3.Close()
		<-done1
		<-done3
		if got := waitMetric(t, s, "tunn_ssh_conns_active", ws443Labels, 2*time.Second, func(v float64) bool { return v == 0 }); got != 0 {
			t.Fatalf("ws443 active after close = %v, want 0", got)
		}
		s.sshLimiter.mu.Lock()
		active := s.sshLimiter.active
		s.sshLimiter.mu.Unlock()
		if active != 0 {
			t.Fatalf("limiter active = %d, want 0", active)
		}
	})
}

func TestTrackedConnActiveLabelIdempotentClose(t *testing.T) {
	t.Parallel()
	s := newSSHTestServer(t, Config{MetricsAddr: "127.0.0.1:0"})
	lim := newSSHConnLimiter(sshConnLimitConfig{
		maxConns: 4, maxConnsPerIP: 4, ratePerIP: rate.Limit(100), burstPerIP: 100, maxEntries: 100, exemptLoopback: false,
	})
	addr := tcpAddr("203.0.113.20", 42000)

	entWS, ok := lim.admitAll(addr)
	if !ok {
		t.Fatal("admitAll ws443 failed")
	}
	s.metrics.IncSSHConnsActive("ws443")
	tcWS := &trackedConn{Conn: newStubConn(addr), limiter: lim, metrics: s.metrics, entry: entWS, activeLabel: "ws443"}

	entTCP, ok := lim.admitAll(addr)
	if !ok {
		t.Fatal("admitAll tcp22 failed")
	}
	s.metrics.IncSSHConnsActive("tcp22")
	tcTCP := &trackedConn{Conn: newStubConn(addr), limiter: lim, metrics: s.metrics, entry: entTCP}

	_ = tcWS.Close()
	_ = tcWS.Close()
	if got := gatherMetricValue(t, s, "tunn_ssh_conns_active", map[string]string{"transport": "ws443"}); got != 0 {
		t.Fatalf("ws443 gauge after double Close = %v, want 0", got)
	}
	if got := gatherMetricValue(t, s, "tunn_ssh_conns_active", map[string]string{"transport": "tcp22"}); got != 1 {
		t.Fatalf("tcp22 gauge while still open = %v, want 1", got)
	}

	_ = tcTCP.Close()
	_ = tcTCP.Close()
	if got := gatherMetricValue(t, s, "tunn_ssh_conns_active", map[string]string{"transport": "tcp22"}); got != 0 {
		t.Fatalf("tcp22 gauge after double Close = %v, want 0", got)
	}
	lim.mu.Lock()
	active := lim.active
	lim.mu.Unlock()
	if active != 0 {
		t.Fatalf("limiter active = %d, want 0", active)
	}
}

// ── 4. Client IP preservation (:443 WebSocket + PROXY protocol) ────────────

// setupRelayAffinityRoom seeds a room with a remote relay at 198.51.100.1, a
// target node, and a tested node that will connect over :443 or PROXY protocol
// so PickRelays proves sess.RemoteAddr() preserved wantIP (not 127.0.0.1).
func setupRelayAffinityRoom(t *testing.T, s *Server, nodeName string) (roomID, adminKey, targetKey string, adminSigner, nodeSigner gossh.Signer) {
	t.Helper()
	adminSigner, adminKey = mintSigner(t)
	room := mustCreateRoom(t, s, adminKey)
	nodeSigner, nodeKey := mintSigner(t)
	remoteKey, targetKey := testKey(t), testKey(t)
	mustAddNode(t, s, room.ID, nodeKey, nodeName)
	mustAddNode(t, s, room.ID, remoteKey, "remote-node")
	mustAddNode(t, s, room.ID, targetKey, "target-node")

	connectNodeHello(t, s, remoteKey, proto.Msg{
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH, proto.StreamRelay},
		Candidates: []link.Candidate{
			{Type: "host", Host: "198.51.100.1", Port: 40000},
			{Type: "srflx", Host: "198.51.100.1", Port: 40000},
		},
	})
	return room.ID, adminKey, targetKey, adminSigner, nodeSigner
}

func assertRelayAffinityForIP(t *testing.T, s *Server, roomID, adminKey, targetKey, nodeName, wantIP string) {
	t.Helper()
	waitFor(t, "both nodes online", func() bool { return len(s.Mesh.Online(roomID)) == 2 })
	if picked := s.Mesh.PickRelays(roomID, adminKey, targetKey, wantIP, nil, 2, nil); len(picked) == 0 || picked[0].Name != nodeName {
		t.Fatalf("PickRelays(callerIP=%s) = %+v, want %s first", wantIP, picked, nodeName)
	}
	if picked := s.Mesh.PickRelays(roomID, adminKey, targetKey, "198.51.100.1", nil, 2, nil); len(picked) == 0 || picked[0].Name != "remote-node" {
		t.Fatalf("PickRelays(callerIP=198.51.100.1) = %+v, want remote-node first", picked)
	}
}

func TestSSH443PreservesClientIP(t *testing.T) {
	t.Parallel()
	s := newSSHTestServer(t, Config{Addr: "127.0.0.1:0", WebAddr: "127.0.0.1:0", WebIPHeader: "X-Real-IP"})
	roomID, adminKey, targetKey, _, nodeSigner := setupRelayAffinityRoom(t, s, "ws-node")

	const wantIP = "203.0.113.77"
	webSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("X-Real-IP", wantIP)
		s.Web.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(webSrv.Close)

	wsAddr := strings.TrimPrefix(webSrv.URL, "http://")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	wsConn, err := ssh443.DialWS(ctx, wsAddr, nodeSigner)
	if err != nil {
		t.Fatalf("ssh443.DialWS: %v", err)
	}
	t.Cleanup(func() { _ = wsConn.Close() })

	cc, chans, reqs, err := gossh.NewClientConn(wsConn, wsAddr, sshClientConfig(nodeSigner))
	if err != nil {
		t.Fatalf("ssh.NewClientConn over :443: %v", err)
	}
	cl := gossh.NewClient(cc, chans, reqs)
	t.Cleanup(func() { _ = cl.Close() })

	connectSSHNodeTunnel(t, cl, proto.Msg{
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH, proto.StreamRelay},
		Candidates: []link.Candidate{
			{Type: "host", Host: "198.51.100.55", Port: 40000},
			{Type: "srflx", Host: "198.51.100.55", Port: 40000},
		},
	})
	assertRelayAffinityForIP(t, s, roomID, adminKey, targetKey, "ws-node", wantIP)
}

func startSSHProxyTestServer(t *testing.T, proxyProto bool) (*Server, string, <-chan string) {
	t.Helper()
	s := newSSHTestServer(t, Config{SSHProxyProtocol: proxyProto})
	seenIPs := make(chan string, 8)
	orig := s.SSH.Handler
	s.SSH.Handler = func(sess ssh.Session) {
		seenIPs <- clientIP(sess.RemoteAddr())
		orig(sess)
	}
	return s, listenSSHTest(t, s, true).Addr().String(), seenIPs
}

func assertSessionSeenIP(t *testing.T, addr, prefix string, signer gossh.Signer, seenIPs <-chan string, wantIP string) {
	t.Helper()
	cl, err := dialSSHWithPrefix(t, addr, prefix, signer)
	if err != nil {
		t.Fatalf("dialSSHWithPrefix: %v", err)
	}
	defer cl.Close()
	if _, _, code := runSSH(t, cl, "info"); code != 0 {
		t.Fatalf("run info exit = %d, want 0", code)
	}
	select {
	case got := <-seenIPs:
		if got != wantIP {
			t.Fatalf("observed clientIP = %q, want %q", got, wantIP)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for observed session RemoteAddr IP")
	}
}

func TestSSHProxyProtocolPreservesClientIP(t *testing.T) {
	t.Parallel()
	s, addr, seenIPs := startSSHProxyTestServer(t, true)
	roomID, adminKey, targetKey, adminSigner, nodeSigner := setupRelayAffinityRoom(t, s, "proxy-node")

	const (
		wantIP      = "203.0.113.77"
		proxyHeader = "PROXY TCP4 203.0.113.77 198.51.100.9 51000 2222\r\n"
	)

	// 1. Node connecting with PROXY v1 header preserves wantIP for PublicIP/Peer Relay affinity.
	nodeCl, err := dialSSHWithPrefix(t, addr, proxyHeader, nodeSigner)
	if err != nil {
		t.Fatalf("dialSSHWithPrefix (node): %v", err)
	}
	t.Cleanup(func() { _ = nodeCl.Close() })
	connectSSHNodeTunnel(t, nodeCl, proto.Msg{
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH, proto.StreamRelay},
		Candidates: []link.Candidate{
			{Type: "host", Host: "198.51.100.55", Port: 40000},
			{Type: "srflx", Host: "198.51.100.55", Port: 40000},
		},
	})
	assertRelayAffinityForIP(t, s, roomID, adminKey, targetKey, "proxy-node", wantIP)

	// 2. Normal sessions with PROXY v1, PROXY v2, and headerless connections.
	v2Hdr := proxyproto.HeaderProxyFromAddrs(2, tcpAddr("198.51.100.88", 52000), tcpAddr("198.51.100.9", 2222))
	var v2Buf bytes.Buffer
	if _, err := v2Hdr.WriteTo(&v2Buf); err != nil {
		t.Fatalf("encode PROXY v2: %v", err)
	}
	assertSessionSeenIP(t, addr, proxyHeader, adminSigner, seenIPs, wantIP)
	assertSessionSeenIP(t, addr, v2Buf.String(), adminSigner, seenIPs, "198.51.100.88")
	assertSessionSeenIP(t, addr, "", adminSigner, seenIPs, "127.0.0.1")
}

func TestSSHProxyProtocolOffAndMalformedHeader(t *testing.T) {
	t.Parallel()

	t.Run("disabled_ignores_proxy_header", func(t *testing.T) {
		t.Parallel()
		s, addr, seenIPs := startSSHProxyTestServer(t, false)
		adminSigner, adminKey := mintSigner(t)
		mustCreateRoom(t, s, adminKey)

		assertSessionSeenIP(t, addr, "", adminSigner, seenIPs, "127.0.0.1")

		const proxyHeader = "PROXY TCP4 203.0.113.77 198.51.100.9 51000 2222\r\n"
		if cl, err := dialSSHWithPrefix(t, addr, proxyHeader, adminSigner); err == nil {
			defer cl.Close()
			if _, _, code := runSSH(t, cl, "info"); code != 0 {
				t.Fatalf("info exit = %d", code)
			}
			select {
			case got := <-seenIPs:
				if got != "127.0.0.1" {
					t.Fatalf("PROXY-prefixed session with flag off reported %q, want 127.0.0.1", got)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for seenIP")
			}
		}
	})

	t.Run("malformed_header_rejected", func(t *testing.T) {
		t.Parallel()
		s := newSSHTestServer(t, Config{MetricsAddr: "127.0.0.1:0", SSHProxyProtocol: true})
		addr := listenSSHTest(t, s, true).Addr().String()

		raw, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer raw.Close()
		if _, err := io.WriteString(raw, "PROXY GARBAGE\r\n"); err != nil {
			t.Fatalf("write malformed header: %v", err)
		}
		_ = raw.SetReadDeadline(time.Now().Add(2 * time.Second))
		if _, err := raw.Read(make([]byte, 16)); err == nil {
			t.Fatalf("expected connection closed after malformed PROXY header")
		}
		waitFor(t, "proxy_header metric incremented", func() bool {
			return gatherMetricValue(t, s, "tunn_ssh_conn_rejected_total", map[string]string{"reason": "proxy_header"}) >= 1
		})
	})
}

func TestSSHProxyProtocolWithLimiter(t *testing.T) {
	t.Parallel()
	s := newSSHTestServer(t, Config{SSHProxyProtocol: true})
	s.sshLimiter = newSSHConnLimiter(sshConnLimitConfig{
		maxConns: 100, maxConnsPerIP: 2, ratePerIP: rate.Limit(1), burstPerIP: 2, maxEntries: 100, exemptLoopback: true,
	})
	var handshakes atomic.Int32
	origCfgCb := s.SSH.ServerConfigCallback
	s.SSH.ServerConfigCallback = func(ctx ssh.Context) *gossh.ServerConfig {
		handshakes.Add(1)
		return origCfgCb(ctx)
	}

	adminSigner, adminKey := mintSigner(t)
	mustCreateRoom(t, s, adminKey)
	addr := listenSSHTest(t, s, true).Addr().String()
	hdrA := "PROXY TCP4 203.0.113.50 198.51.100.9 51000 2222\r\n"
	hdrB := "PROXY TCP4 203.0.113.51 198.51.100.9 51001 2222\r\n"

	cl1, err := dialSSHWithPrefix(t, addr, hdrA, adminSigner)
	if err != nil {
		t.Fatalf("client A conn 1: %v", err)
	}
	defer cl1.Close()
	cl2, err := dialSSHWithPrefix(t, addr, hdrA, adminSigner)
	if err != nil {
		t.Fatalf("client A conn 2: %v", err)
	}
	defer cl2.Close()

	hsBefore := handshakes.Load()
	if cl3, err := dialSSHWithPrefix(t, addr, hdrA, adminSigner); err == nil {
		_ = cl3.Close()
		t.Fatalf("client A conn 3 succeeded, want rejection by per-IP limit")
	}
	if hsAfter := handshakes.Load(); hsAfter != hsBefore {
		t.Fatalf("rejected conn entered SSH handshake: %d -> %d", hsBefore, hsAfter)
	}
	clB, err := dialSSHWithPrefix(t, addr, hdrB, adminSigner)
	if err != nil {
		t.Fatalf("client B conn 1: %v", err)
	}
	defer clB.Close()
}

// ── 5. CreateRoom rate limiter (unit + shell() E2E) ────────────────────────

func TestRoomCreateLimiterPerIPAndGlobalAtomic(t *testing.T) {
	t.Parallel()
	clock, advance := newTestClock()
	lim := newRoomCreateLimiter(roomCreateLimitConfig{
		ratePerIP: rate.Every(12 * time.Minute), burstPerIP: 5, rateGlobal: rate.Every(2 * time.Second), burstGlobal: 30, maxEntries: 100, now: clock,
	})

	for i := range 5 {
		addr := tcpAddr("2001:db8:abcd:1::"+string(rune('1'+i)), 1000+i)
		if ok, scope := lim.allow(addr); !ok {
			t.Fatalf("same /64 attempt %d rejected (scope=%q)", i+1, scope)
		}
	}
	v6same := tcpAddr("2001:db8:abcd:1::99", 2000)
	if ok, scope := lim.allow(v6same); ok || scope != "ip" {
		t.Fatalf("6th same-/64 = (%v, %q), want (false, ip)", ok, scope)
	}
	// Rejected per-IP attempt must not burn a global token (25 remaining).
	for i := range 25 {
		addr := &net.TCPAddr{IP: net.IPv4(203, 0, 113, byte(i+1)), Port: 3000 + i}
		if ok, scope := lim.allow(addr); !ok {
			t.Fatalf("distinct IP %d rejected (scope=%q)", i+1, scope)
		}
	}
	freshIP := tcpAddr("198.51.100.77", 4000)
	if ok, scope := lim.allow(freshIP); ok || scope != "global" {
		t.Fatalf("31st global = (%v, %q), want (false, global)", ok, scope)
	}
	// Rejected global attempt must not burn freshIP's per-IP tokens.
	advance(12 * time.Second)
	for i := range 5 {
		if ok, scope := lim.allow(freshIP); !ok {
			t.Fatalf("freshIP attempt %d rejected (scope=%q)", i+1, scope)
		}
	}
	if ok, scope := lim.allow(freshIP); ok || scope != "ip" {
		t.Fatalf("freshIP 6th = (%v, %q), want (false, ip)", ok, scope)
	}
	advance(12 * time.Minute)
	if ok, scope := lim.allow(v6same); !ok {
		t.Fatalf("v6same after 12m refill rejected (scope=%q)", scope)
	}
}

func TestRoomCreateLimiterLRUEviction(t *testing.T) {
	t.Parallel()
	clock, _ := newTestClock()
	lim := newRoomCreateLimiter(roomCreateLimitConfig{
		ratePerIP: rate.Every(12 * time.Minute), burstPerIP: 5, rateGlobal: rate.Every(2 * time.Second), burstGlobal: 30, maxEntries: 3, now: clock,
	})
	ip1, ip2, ip3, ip4 := tcpAddr("203.0.113.1", 1), tcpAddr("203.0.113.2", 2), tcpAddr("203.0.113.3", 3), tcpAddr("203.0.113.4", 4)
	lim.allow(ip1)
	lim.allow(ip2)
	lim.allow(ip3)
	lim.allow(ip1) // touch ip1 -> ip2 becomes LRU
	lim.allow(ip4)

	lim.mu.Lock()
	tableLen := len(lim.entries)
	_, has1 := lim.entries[netip.MustParsePrefix("203.0.113.1/32")]
	_, has2 := lim.entries[netip.MustParsePrefix("203.0.113.2/32")]
	_, has3 := lim.entries[netip.MustParsePrefix("203.0.113.3/32")]
	_, has4 := lim.entries[netip.MustParsePrefix("203.0.113.4/32")]
	lim.mu.Unlock()
	if tableLen != 3 || !has1 || has2 || !has3 || !has4 {
		t.Fatalf("entries len=%d presence=(%v,%v,%v,%v), want 3 (true,false,true,true)", tableLen, has1, has2, has3, has4)
	}
}

func TestShellCreateRoomRateLimit(t *testing.T) {
	t.Parallel()
	s := newSSHTestServer(t, Config{})
	s.tea = func(sess ssh.Session) { _ = sess.Exit(0) }
	addr := listenSSHTest(t, s, true).Addr().String()

	existingSigner, existingKey := mintSigner(t)
	mustCreateRoom(t, s, existingKey)

	// 1. Unknown key without PTY gets help, creates no room, burns no tokens.
	noPtySigner, noPtyKey := mintSigner(t)
	if out, _, code := openTUIShell(t, addr, noPtySigner); code != 0 || !strings.Contains(out, "tunn.sh") {
		t.Fatalf("no-PTY unknown: code=%d out=%q", code, out)
	}
	if _, ok, _ := s.Mesh.Store.Lookup(noPtyKey); ok {
		t.Fatalf("no-PTY unknown unexpectedly created a room")
	}

	// 2. Five unknown keys with PTY create 5 rooms; 6th is rate-limited with CRLF.
	for i := range 5 {
		signer, key := mintSigner(t)
		if _, errOut, code := openTUIShellWithPTY(t, addr, signer); code != 0 {
			t.Fatalf("create room %d: code=%d stderr=%q", i+1, code, errOut)
		}
		if _, ok, _ := s.Mesh.Store.Lookup(key); !ok {
			t.Fatalf("create room %d: key not in store", i+1)
		}
	}
	sixthSigner, sixthKey := mintSigner(t)
	if _, errOut, code := openTUIShellWithPTY(t, addr, sixthSigner); code != 1 || !strings.Contains(errOut, "too many rooms created recently") || !strings.Contains(errOut, "\r\n") {
		t.Fatalf("6th room creation = (code=%d stderr=%q), want 1 + CRLF rate-limit", code, errOut)
	}
	if _, ok, _ := s.Mesh.Store.Lookup(sixthKey); ok {
		t.Fatalf("6th rate-limited key unexpectedly created a room")
	}

	// 3. Existing key is never rate-limited.
	if _, errOut, code := openTUIShellWithPTY(t, addr, existingSigner); code != 0 {
		t.Fatalf("existing key after exhaustion: code=%d stderr=%q", code, errOut)
	}
}

// ── 6. Node data-stream aggregate rate limiting ────────────────────────────

func TestNodeRateFromConfig(t *testing.T) {
	const bytesPerSec, burst, payload = 200_000, 10_000, 60_000
	s := newSSHTestServer(t, Config{NodeRate: bytesPerSec, NodeBurst: burst})
	if s.Mesh.NodeRate != bytesPerSec || s.Mesh.NodeBurst != burst {
		t.Fatalf("mesh rate/burst = %d/%d; want %d/%d", s.Mesh.NodeRate, s.Mesh.NodeBurst, bytesPerSec, burst)
	}
	admin, gpu, box := testKey(t), testKey(t), testKey(t)
	room := mustCreateRoom(t, s, admin)
	mustAddNode(t, s, room.ID, gpu, "gpu")
	mustAddNode(t, s, room.ID, box, "box")
	gpuNode := connectFakeNode(t, s, gpu)
	boxNode := connectFakeNode(t, s, box)
	waitFor(t, "both nodes online", func() bool { return len(s.Mesh.Online(room.ID)) == 2 })

	serveNode := func(node *yamux.Session) (received chan int64, burstSeen, firstRead chan struct{}) {
		received = make(chan int64, 8)
		burstSeen = make(chan struct{}, 8)
		firstRead = make(chan struct{}, 16)
		go func() {
			for {
				st, err := node.AcceptStream()
				if err != nil {
					return
				}
				go func() {
					defer st.Close()
					if _, err := proto.ReadStreamHeader(st); err != nil {
						return
					}
					var n int64
					signalled, readSignalled := false, false
					buf := make([]byte, 4096)
					for {
						k, err := st.Read(buf)
						if k > 0 {
							if !readSignalled {
								readSignalled = true
								select {
								case firstRead <- struct{}{}:
								default:
								}
							}
							n += int64(k)
							if !signalled && n >= burst {
								signalled = true
								burstSeen <- struct{}{}
							}
						}
						if err != nil {
							break
						}
					}
					received <- n
				}()
			}
		}()
		return received, burstSeen, firstRead
	}
	gpuRecv, gpuBurst, gpuRead := serveNode(gpuNode)
	boxRecv, _, _ := serveNode(boxNode)

	relayTo := func(host string) (net.Conn, chan struct{}) {
		tg, err := s.Mesh.Resolve(admin, mesh.TargetHost(host))
		if err != nil {
			t.Fatal(err)
		}
		st, err := s.Mesh.Open(context.Background(), tg, proto.StreamSSH)
		if err != nil {
			t.Fatal(err)
		}
		caller, edge := net.Pipe()
		ended := make(chan struct{})
		go func() { st.Relay(edge, nil); close(ended) }()
		return caller, ended
	}

	// 1. First session to gpu spends burst immediately, then paces at bytesPerSec.
	caller, _ := relayTo("gpu")
	start := time.Now()
	if _, err := caller.Write(make([]byte, payload)); err != nil {
		t.Fatal(err)
	}
	caller.Close()
	if n := <-gpuRecv; n != payload {
		t.Fatalf("gpu session 1 received %d bytes; want %d", n, payload)
	}
	<-gpuBurst
	want := time.Duration(payload-burst) * time.Second / bytesPerSec
	if d := time.Since(start); d < want*8/10 || d > 2*time.Second {
		t.Fatalf("gpu session 1 took %s; want >= %s and <= 2s (nominal %s)", d, want*8/10, want)
	}

	// 2. Second session to gpu shares the depleted bucket (no fresh burst).
	caller2, _ := relayTo("gpu")
	start = time.Now()
	if _, err := caller2.Write(make([]byte, payload)); err != nil {
		t.Fatal(err)
	}
	caller2.Close()
	if n := <-gpuRecv; n != payload {
		t.Fatalf("gpu session 2 received %d bytes; want %d", n, payload)
	}
	<-gpuBurst
	wantFull := time.Duration(payload) * time.Second / bytesPerSec
	if d2 := time.Since(start); d2 < wantFull*8/10 || d2 > 2*time.Second {
		t.Fatalf("gpu session 2 took %s; want >= %s and <= 2s (nominal %s, shared depleted bucket)", d2, wantFull*8/10, wantFull)
	}

	// 3. Different node (box) has its own fresh bucket.
	boxCaller, _ := relayTo("box")
	start = time.Now()
	if _, err := boxCaller.Write(make([]byte, burst)); err != nil {
		t.Fatal(err)
	}
	boxCaller.Close()
	if n := <-boxRecv; n != burst {
		t.Fatalf("box received %d bytes; want %d", n, burst)
	}
	if db := time.Since(start); db > 2*time.Second {
		t.Fatalf("box burst-sized write took %s; want own unshaped bucket (<2s)", db)
	}

	// 4. Closing one stream mid-transfer ends promptly without affecting sibling.
	for len(gpuRead) > 0 {
		<-gpuRead
	}
	cA, endedA := relayTo("gpu")
	cB, endedB := relayTo("gpu")
	go cA.Write(make([]byte, payload*10))
	errB := make(chan error, 1)
	go func() {
		_, err := cB.Write(make([]byte, payload/2))
		cB.Close()
		errB <- err
	}()
	select {
	case <-gpuRead:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for gpu stream to begin transferring")
	}
	start = time.Now()
	cA.Close()
	select {
	case <-endedA:
	case <-time.After(2 * time.Second):
		t.Fatalf("stream A still waiting on limiter %s after caller closed", time.Since(start))
	}
	if err := <-errB; err != nil {
		t.Fatalf("sibling stream B write failed: %v", err)
	}
	select {
	case <-endedB:
	case <-time.After(2 * time.Second):
		t.Fatal("sibling stream B did not finish")
	}
	gotA, gotB := <-gpuRecv, <-gpuRecv
	if gotA != payload/2 && gotB != payload/2 {
		t.Fatalf("neither stream delivered full stream B payload (%d, %d; want %d)", gotA, gotB, payload/2)
	}
}

func TestSSHUnauthSubCapProtectsKnownAndWS443(t *testing.T) {
	t.Parallel()

	s := newSSHTestServer(t, Config{
		Addr:              "127.0.0.1:0",
		WebAddr:           "127.0.0.1:0",
		MetricsAddr:       "127.0.0.1:0",
		sshMaxUnauthConns: 3,
	})
	if s.sshLimiter.maxUnauthConns != 3 {
		t.Fatalf("maxUnauthConns = %d, want 3", s.sshLimiter.maxUnauthConns)
	}
	s.sshLimiter = newSSHConnLimiter(sshConnLimitConfig{
		maxConns:       10,
		maxUnauthConns: 3,
		maxConnsPerIP:  10,
		ratePerIP:      rate.Limit(100),
		burstPerIP:     100,
		maxEntries:     100,
		exemptLoopback: true,
	})

	addr := listenSSHTest(t, s, true).Addr().String()
	webSrv := httptest.NewServer(s.Web.Handler)
	t.Cleanup(webSrv.Close)

	knownSigner, knownKey := mintSigner(t)
	room := mustCreateRoom(t, s, knownKey)

	// Fill all 3 unauth sub-cap slots with a mix of keyless and unknown-key conns.
	u1 := dialKeylessSSH(t, addr)
	u2 := dialKeylessSSH(t, addr)
	unkSigner1, _ := mintSigner(t)
	u3 := dialSSH(t, addr, unkSigner1)
	if got := s.sshLimiter.unauthCount(); got != 3 {
		t.Fatalf("unauthCount = %d, want 3", got)
	}

	// Further keyless and unknown-key connections must be rejected by unauth_cap
	// without polluting auth_failed.
	if c, err := gossh.Dial("tcp", addr, keylessClientConfig("tunn", nil)); err == nil {
		_ = c.Close()
		t.Fatal("4th keyless conn succeeded past unauth sub-cap")
	}
	unkSigner2, _ := mintSigner(t)
	if c, err := gossh.Dial("tcp", addr, sshClientConfig(unkSigner2)); err == nil {
		_ = c.Close()
		t.Fatal("4th unknown-key conn succeeded past unauth sub-cap")
	}
	if got := waitMetric(t, s, "tunn_ssh_conn_rejected_total", map[string]string{"reason": "unauth_cap"}, 2*time.Second, func(v float64) bool { return v >= 2 }); got < 2 {
		t.Fatalf("unauth_cap rejections = %v, want >= 2", got)
	}
	if got := gatherMetricValue(t, s, "tunn_ssh_conn_rejected_total", map[string]string{"reason": "auth_failed"}); got != 0 {
		t.Fatalf("auth_failed = %v, want 0 (unauth_cap must not double-count)", got)
	}

	// Known-key :22 TCP connection MUST still succeed while unauth sub-cap is full.
	knownTCP := dialSSH(t, addr, knownSigner)
	if out := mustRunSSH(t, knownTCP, "info"); !strings.Contains(out, room.ID) {
		t.Fatalf("known :22 info = %q, want room %s", out, room.ID)
	}

	// Known-key :443 WebSocket SSH connection MUST still succeed while unauth sub-cap is full.
	wsAddr := strings.TrimPrefix(webSrv.URL, "http://")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsConn, err := ssh443.DialWS(ctx, wsAddr, knownSigner)
	if err != nil {
		t.Fatalf("ssh443.DialWS while unauth cap full: %v", err)
	}
	t.Cleanup(func() { _ = wsConn.Close() })
	cc, chans, reqs, err := gossh.NewClientConn(wsConn, wsAddr, sshClientConfig(knownSigner))
	if err != nil {
		t.Fatalf("gossh.NewClientConn over :443 while unauth cap full: %v", err)
	}
	knownWS := gossh.NewClient(cc, chans, reqs)
	t.Cleanup(func() { _ = knownWS.Close() })
	if out := mustRunSSH(t, knownWS, "info"); !strings.Contains(out, room.ID) {
		t.Fatalf("known :443 info = %q, want room %s", out, room.ID)
	}

	// Closing 1 unauth conn frees a slot so a new unauth conn succeeds.
	_ = u1.Close()
	waitFor(t, "unauth slot released after u1 close", func() bool {
		return s.sshLimiter.unauthCount() == 2
	})
	u4 := dialKeylessSSH(t, addr)

	// Clean up everything and verify zero leaked slots.
	_ = u2.Close()
	_ = u3.Close()
	_ = u4.Close()
	_ = knownTCP.Close()
	_ = knownWS.Close()
	waitFor(t, "all sshLimiter slots drained", func() bool {
		s.sshLimiter.mu.Lock()
		defer s.sshLimiter.mu.Unlock()
		return s.sshLimiter.unauthActive == 0 && s.sshLimiter.active == 0
	})
}
