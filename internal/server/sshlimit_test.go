package server

import (
	"errors"
	"net"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/ssh"
	proxyproto "github.com/pires/go-proxyproto"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/time/rate"
)

// ── Synthetic listener/conn helpers for deterministic limiter tests ────────

type stubAddr string

func (a stubAddr) Network() string { return "tcp" }
func (a stubAddr) String() string  { return string(a) }

type stubConn struct {
	net.Conn
	remote net.Addr
	closed atomic.Int32
}

func newStubConn(remote net.Addr) *stubConn {
	return &stubConn{remote: remote}
}

func (c *stubConn) RemoteAddr() net.Addr { return c.remote }
func (c *stubConn) Close() error {
	c.closed.Add(1)
	return nil
}

type stubListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newStubListener() *stubListener {
	return &stubListener{
		ch:     make(chan net.Conn, 64),
		closed: make(chan struct{}),
	}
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

// ── 1. HandshakeTimeout ────────────────────────────────────────────────────

func TestSSHHandshakeTimeout(t *testing.T) {
	t.Parallel()

	s, err := New(Config{
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
		Public:      "tunn.sh",
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	if s.SSH.HandshakeTimeout != 15*time.Second {
		t.Fatalf("default HandshakeTimeout = %v, want 15s", s.SSH.HandshakeTimeout)
	}

	// Shorten for a fast unit test.
	s.SSH.HandshakeTimeout = 80 * time.Millisecond

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = s.Close()
		t.Fatalf("net.Listen: %v", err)
	}
	go func() { _ = s.SSH.Serve(s.WrapSSHListener(ln)) }()
	t.Cleanup(func() { _ = s.Close() })

	// Connect raw TCP and never send an SSH banner.
	conn, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("net.Dial: %v", err)
	}
	defer conn.Close()

	// Drain server banner (if any) and wait for EOF/reset caused by timeout.
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	start := time.Now()
	buf := make([]byte, 256)
	for {
		_, err := conn.Read(buf)
		if err != nil {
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

// ── 2. IP Bucketing ────────────────────────────────────────────────────────

func TestIPBucket(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		addr         net.Addr
		wantPrefix   string
		wantLoopback bool
		wantOK       bool
	}{
		{
			name:       "ipv4 tcpaddr",
			addr:       &net.TCPAddr{IP: net.ParseIP("203.0.113.1"), Port: 12345},
			wantPrefix: "203.0.113.1/32",
			wantOK:     true,
		},
		{
			name:       "ipv4-mapped ipv6 maps to ipv4 /32",
			addr:       &net.TCPAddr{IP: net.ParseIP("::ffff:203.0.113.1"), Port: 12345},
			wantPrefix: "203.0.113.1/32",
			wantOK:     true,
		},
		{
			name:       "ipv6 /64 mask",
			addr:       &net.TCPAddr{IP: net.ParseIP("2001:db8:1:2::abcd"), Port: 12345},
			wantPrefix: "2001:db8:1:2::/64",
			wantOK:     true,
		},
		{
			name:       "ipv6 with zone stripped",
			addr:       &net.TCPAddr{IP: net.ParseIP("fe80::1234"), Port: 22, Zone: "eth0"},
			wantPrefix: "fe80::/64",
			wantOK:     true,
		},
		{
			name:         "ipv4 loopback",
			addr:         &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 54321},
			wantPrefix:   "127.0.0.1/32",
			wantLoopback: true,
			wantOK:       true,
		},
		{
			name:         "ipv6 loopback",
			addr:         &net.TCPAddr{IP: net.ParseIP("::1"), Port: 54321},
			wantPrefix:   "::/64",
			wantLoopback: true,
			wantOK:       true,
		},
		{
			name:   "nil addr",
			addr:   nil,
			wantOK: false,
		},
		{
			name:   "typed nil tcpaddr",
			addr:   (*net.TCPAddr)(nil),
			wantOK: false,
		},
		{
			name:   "unparseable addr",
			addr:   stubAddr("not-an-ip"),
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			prefix, loopback, ok := ipBucket(tc.addr)
			if ok != tc.wantOK {
				t.Fatalf("ipBucket(%v) ok = %v, want %v", tc.addr, ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if prefix.String() != tc.wantPrefix {
				t.Fatalf("ipBucket(%v) prefix = %q, want %q", tc.addr, prefix.String(), tc.wantPrefix)
			}
			if loopback != tc.wantLoopback {
				t.Fatalf("ipBucket(%v) loopback = %v, want %v", tc.addr, loopback, tc.wantLoopback)
			}
		})
	}
}

// ── 3. sshLimitListener unit tests ─────────────────────────────────────────

func TestSSHLimitListenerIPv4AndIPv6Bucketing(t *testing.T) {
	t.Parallel()

	base := newStubListener()
	lim := newSSHConnLimiter(sshConnLimitConfig{
		maxConns:       100,
		maxConnsPerIP:  2,
		ratePerIP:      rate.Limit(100),
		burstPerIP:     100,
		maxEntries:     100,
		exemptLoopback: true,
	})
	ln := &sshLimitListener{Listener: base, limiter: lim}
	defer ln.Close()

	// Two connections in 2001:db8:1:2::/64 fill the per-IP concurrency limit (2).
	v6a := newStubConn(&net.TCPAddr{IP: net.ParseIP("2001:db8:1:2::1"), Port: 1001})
	v6b := newStubConn(&net.TCPAddr{IP: net.ParseIP("2001:db8:1:2::ffff"), Port: 1002})
	// Third in the SAME /64 must be rejected and closed inside Accept().
	v6c := newStubConn(&net.TCPAddr{IP: net.ParseIP("2001:db8:1:2::42"), Port: 1003})
	// Address in a DIFFERENT /64 must be accepted.
	v6other := newStubConn(&net.TCPAddr{IP: net.ParseIP("2001:db8:1:3::1"), Port: 1004})

	base.ch <- v6a
	base.ch <- v6b
	base.ch <- v6c
	base.ch <- v6other

	c1, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	c2, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	// Next Accept skips v6c (closing it) and returns v6other.
	c3, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	if v6c.closed.Load() != 1 {
		t.Fatalf("same-/64 3rd conn closed = %d, want 1", v6c.closed.Load())
	}
	if c3.RemoteAddr() != v6other.remote {
		t.Fatalf("c3 remote = %v, want %v", c3.RemoteAddr(), v6other.remote)
	}
	_ = c1.Close()
	_ = c2.Close()
	_ = c3.Close()

	// IPv4 and IPv4-mapped IPv6 share the same /32 bucket.
	v4a := newStubConn(&net.TCPAddr{IP: net.ParseIP("203.0.113.10"), Port: 2001})
	v4mapped := newStubConn(&net.TCPAddr{IP: net.ParseIP("::ffff:203.0.113.10"), Port: 2002})
	v4third := newStubConn(&net.TCPAddr{IP: net.ParseIP("203.0.113.10"), Port: 2003})
	v4diff := newStubConn(&net.TCPAddr{IP: net.ParseIP("203.0.113.11"), Port: 2004})

	base.ch <- v4a
	base.ch <- v4mapped
	base.ch <- v4third
	base.ch <- v4diff

	m1, _ := ln.Accept()
	m2, _ := ln.Accept()
	m3, _ := ln.Accept()
	if v4third.closed.Load() != 1 {
		t.Fatalf("3rd conn on IPv4/mapped bucket closed = %d, want 1", v4third.closed.Load())
	}
	if m3.RemoteAddr() != v4diff.remote {
		t.Fatalf("m3 remote = %v, want %v", m3.RemoteAddr(), v4diff.remote)
	}
	_ = m1.Close()
	_ = m2.Close()
	_ = m3.Close()
}

func TestSSHLimitListenerGlobalCapAndIdempotentClose(t *testing.T) {
	t.Parallel()

	base := newStubListener()
	lim := newSSHConnLimiter(sshConnLimitConfig{
		maxConns:       3,
		maxConnsPerIP:  8,
		ratePerIP:      rate.Limit(100),
		burstPerIP:     100,
		maxEntries:     100,
		exemptLoopback: true,
	})
	ln := &sshLimitListener{Listener: base, limiter: lim}
	defer ln.Close()

	s1 := newStubConn(&net.TCPAddr{IP: net.ParseIP("203.0.113.1"), Port: 1})
	s2 := newStubConn(&net.TCPAddr{IP: net.ParseIP("203.0.113.2"), Port: 2})
	s3 := newStubConn(&net.TCPAddr{IP: net.ParseIP("203.0.113.3"), Port: 3})
	s4 := newStubConn(&net.TCPAddr{IP: net.ParseIP("203.0.113.4"), Port: 4})
	s5 := newStubConn(&net.TCPAddr{IP: net.ParseIP("203.0.113.5"), Port: 5})

	base.ch <- s1
	base.ch <- s2
	base.ch <- s3
	base.ch <- s4

	c1, _ := ln.Accept()
	c2, _ := ln.Accept()
	c3, _ := ln.Accept()

	// Close c1 TWICE to verify sync.Once prevents double decrement.
	// First verify s4 is rejected while all 3 are open.
	done := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		done <- c
	}()

	// Wait for s4 to be rejected and closed.
	deadline := time.Now().Add(2 * time.Second)
	for s4.closed.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if s4.closed.Load() != 1 {
		t.Fatalf("s4 should have been closed at global cap; closed = %d", s4.closed.Load())
	}

	// Double close c1 -> global active drops from 3 to 2 (not 1!).
	_ = c1.Close()
	_ = c1.Close()
	lim.mu.Lock()
	gotActive := lim.active
	lim.mu.Unlock()
	if gotActive != 2 {
		t.Fatalf("active after double Close = %d, want 2", gotActive)
	}

	// Now s5 should be accepted.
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

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	lim := newSSHConnLimiter(sshConnLimitConfig{
		maxConns:       100,
		maxConnsPerIP:  8,
		ratePerIP:      rate.Limit(4), // 4/s -> 1 token every 250ms
		burstPerIP:     8,
		maxEntries:     100,
		exemptLoopback: true,
		now:            clock,
	})
	ip := &net.TCPAddr{IP: net.ParseIP("203.0.113.20"), Port: 40000}

	// Burst of 8 succeeds (closing each immediately so concurrency stays <= 1).
	for i := range 8 {
		ent, ok := lim.admitAll(ip)
		if !ok {
			t.Fatalf("burst conn %d rejected unexpectedly", i+1)
		}
		lim.release(ent)
	}
	// 9th at same timestamp is rejected by rate limit.
	if _, ok := lim.admitAll(ip); ok {
		t.Fatalf("9th conn at t0 should be rate-limited")
	}

	// Advance 250ms -> 1 token refills -> succeeds.
	advance(250 * time.Millisecond)
	ent, ok := lim.admitAll(ip)
	if !ok {
		t.Fatalf("conn after 250ms refill should succeed")
	}
	lim.release(ent)
}

func TestSSHLimitListenerLRUEviction(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	lim := newSSHConnLimiter(sshConnLimitConfig{
		maxConns:       100,
		maxConnsPerIP:  8,
		ratePerIP:      rate.Limit(4),
		burstPerIP:     8,
		maxEntries:     3,
		exemptLoopback: true,
		now:            func() time.Time { return now },
	})

	ip1 := &net.TCPAddr{IP: net.ParseIP("203.0.113.1"), Port: 1}
	ip2 := &net.TCPAddr{IP: net.ParseIP("203.0.113.2"), Port: 2}
	ip3 := &net.TCPAddr{IP: net.ParseIP("203.0.113.3"), Port: 3}
	ip4 := &net.TCPAddr{IP: net.ParseIP("203.0.113.4"), Port: 4}

	// ip1: idle, ip2: ACTIVE, ip3: idle.
	e1, ok := lim.admitAll(ip1)
	if !ok {
		t.Fatal("ip1")
	}
	lim.release(e1)

	e2, ok := lim.admitAll(ip2)
	if !ok {
		t.Fatal("ip2")
	}
	// keep e2 active!

	e3, ok := lim.admitAll(ip3)
	if !ok {
		t.Fatal("ip3")
	}
	lim.release(e3)

	// Touch ip1 so LRU order from front->back is: ip1 (idle), ip3 (idle), ip2 (active).
	// Wait: back is ip2 (active), then ip3 (idle), then ip1 (idle).
	// When ip4 arrives, ip2 is active so it MUST be skipped and ip3 (LRU idle) evicted!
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

	if tableLen != 3 {
		t.Fatalf("entries len = %d, want 3 (must not clear whole map)", tableLen)
	}
	if !has1 || !has2 || has3 || !has4 {
		t.Fatalf("entries presence = (ip1:%v ip2:%v ip3:%v ip4:%v), want (true true false true)", has1, has2, has3, has4)
	}
	lim.release(e2)

	// Small-cap fallback: when ALL entries are active, a new IP does not panic or underflow on release.
	small := newSSHConnLimiter(sshConnLimitConfig{
		maxConns:       10,
		maxConnsPerIP:  2,
		ratePerIP:      rate.Limit(4),
		burstPerIP:     8,
		maxEntries:     2,
		exemptLoopback: true,
		now:            func() time.Time { return now },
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
		maxConns:       32,
		maxConnsPerIP:  8,
		ratePerIP:      rate.Limit(4),
		burstPerIP:     8,
		maxEntries:     100,
		exemptLoopback: true,
	})

	v4lo := &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 10000}
	v6lo := &net.TCPAddr{IP: net.ParseIP("::1"), Port: 10001}

	var ents []*sshIPEntry
	for i := range 12 {
		ent, ok := lim.admitAll(v4lo)
		if !ok {
			t.Fatalf("ipv4 loopback conn %d rejected", i+1)
		}
		ents = append(ents, ent)
	}
	for i := range 12 {
		ent, ok := lim.admitAll(v6lo)
		if !ok {
			t.Fatalf("ipv6 loopback conn %d rejected", i+1)
		}
		ents = append(ents, ent)
	}
	for _, ent := range ents {
		lim.release(ent)
	}
}

// ── 4. PROXY protocol + limiter integration ────────────────────────────────

func TestSSHProxyProtocolWithLimiter(t *testing.T) {
	prev := proxyproto.DefaultPolicy
	t.Cleanup(func() { proxyproto.DefaultPolicy = prev })

	s, err := New(Config{
		HostKeyPath:      filepath.Join(t.TempDir(), "host_ed25519"),
		Public:           "tunn.sh",
		SSHProxyProtocol: true,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}

	// Tight per-IP limit (2 concurrent, burst 2) with loopback exempted:
	// the proxy peer is 127.0.0.1, so enforcement proves we rate-limit on the
	// real client IP parsed from the PROXY header, not the proxy socket peer.
	s.sshLimiter = newSSHConnLimiter(sshConnLimitConfig{
		maxConns:       100,
		maxConnsPerIP:  2,
		ratePerIP:      rate.Limit(1),
		burstPerIP:     2,
		maxEntries:     100,
		exemptLoopback: true,
	})

	var handshakes atomic.Int32
	origCfgCb := s.SSH.ServerConfigCallback
	s.SSH.ServerConfigCallback = func(ctx ssh.Context) *gossh.ServerConfig {
		handshakes.Add(1)
		return origCfgCb(ctx)
	}

	adminSigner, adminKey := mintSigner(t)
	if _, err := s.Mesh.Store.CreateRoom(adminKey); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = s.Close()
		t.Fatalf("net.Listen: %v", err)
	}
	go func() { _ = s.SSH.Serve(s.WrapSSHListener(ln)) }()
	t.Cleanup(func() { _ = s.Close() })

	addr := ln.Addr().String()
	hdrA := "PROXY TCP4 203.0.113.50 198.51.100.9 51000 2222\r\n"
	hdrB := "PROXY TCP4 203.0.113.51 198.51.100.9 51001 2222\r\n"

	// 1st and 2nd connections from client A succeed.
	cl1, err := dialSSHWithPrefix(t, addr, hdrA, adminSigner)
	if err != nil {
		t.Fatalf("client A conn 1 failed: %v", err)
	}
	defer cl1.Close()

	cl2, err := dialSSHWithPrefix(t, addr, hdrA, adminSigner)
	if err != nil {
		t.Fatalf("client A conn 2 failed: %v", err)
	}
	defer cl2.Close()

	hsBefore := handshakes.Load()

	// 3rd concurrent connection from client A must be rejected BEFORE SSH handshake.
	cl3, err := dialSSHWithPrefix(t, addr, hdrA, adminSigner)
	if err == nil {
		_ = cl3.Close()
		t.Fatalf("client A conn 3 succeeded, want rejection by per-IP limit")
	}
	if hsAfter := handshakes.Load(); hsAfter != hsBefore {
		t.Fatalf("rejected conn entered SSH handshake: handshakes %d -> %d", hsBefore, hsAfter)
	}

	// Client B (different real IP in PROXY header) must still succeed.
	clB, err := dialSSHWithPrefix(t, addr, hdrB, adminSigner)
	if err != nil {
		t.Fatalf("client B conn 1 failed: %v", err)
	}
	defer clB.Close()
}

// ── 5. CreateRoom rate limiter unit tests ──────────────────────────────────

func TestRoomCreateLimiterPerIPAndGlobalAtomic(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	lim := newRoomCreateLimiter(roomCreateLimitConfig{
		ratePerIP:   rate.Every(12 * time.Minute),
		burstPerIP:  5,
		rateGlobal:  rate.Every(2 * time.Second),
		burstGlobal: 30,
		maxEntries:  100,
		now:         clock,
	})

	// 5 creations from same IPv6 /64 succeed, 6th rejected with scope "ip".
	for i := range 5 {
		addr := &net.TCPAddr{IP: net.ParseIP("2001:db8:abcd:1::" + string(rune('1'+i))), Port: 1000 + i}
		if ok, scope := lim.allow(addr); !ok {
			t.Fatalf("same /64 attempt %d rejected (scope=%q)", i+1, scope)
		}
	}
	v6same := &net.TCPAddr{IP: net.ParseIP("2001:db8:abcd:1::99"), Port: 2000}
	if ok, scope := lim.allow(v6same); ok || scope != "ip" {
		t.Fatalf("6th same-/64 attempt = (%v, %q), want (false, \"ip\")", ok, scope)
	}

	// Crucially, the rejected 6th attempt must NOT have burned a global token!
	// We have used 5 global tokens so far, so 25 more distinct IPs must succeed.
	for i := range 25 {
		addr := &net.TCPAddr{IP: net.IPv4(203, 0, 113, byte(i+1)), Port: 3000 + i}
		if ok, scope := lim.allow(addr); !ok {
			t.Fatalf("distinct IP %d (global #%d) rejected (scope=%q)", i+1, 5+i+1, scope)
		}
	}

	// 31st global attempt from a fresh IP must be rejected with scope "global".
	freshIP := &net.TCPAddr{IP: net.ParseIP("198.51.100.77"), Port: 4000}
	if ok, scope := lim.allow(freshIP); ok || scope != "global" {
		t.Fatalf("31st global attempt = (%v, %q), want (false, \"global\")", ok, scope)
	}

	// Crucially, the global-rejected attempt must NOT have burned freshIP's
	// per-IP tokens: advance 12s (6 global tokens refill) so freshIP gets its
	// full burst of 5 and the 6th is rejected specifically by its per-IP cap.
	advance(12 * time.Second)
	for i := range 5 {
		if ok, scope := lim.allow(freshIP); !ok {
			t.Fatalf("freshIP attempt %d after global refill rejected (scope=%q)", i+1, scope)
		}
	}
	if ok, scope := lim.allow(freshIP); ok || scope != "ip" {
		t.Fatalf("freshIP 6th attempt = (%v, %q), want (false, \"ip\")", ok, scope)
	}

	// Advancing 12 minutes refills 1 token for v6same.
	advance(12 * time.Minute)
	if ok, scope := lim.allow(v6same); !ok {
		t.Fatalf("v6same after 12m refill rejected (scope=%q)", scope)
	}
}

func TestRoomCreateLimiterLRUEviction(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	lim := newRoomCreateLimiter(roomCreateLimitConfig{
		ratePerIP:   rate.Every(12 * time.Minute),
		burstPerIP:  5,
		rateGlobal:  rate.Every(2 * time.Second),
		burstGlobal: 30,
		maxEntries:  3,
		now:         func() time.Time { return now },
	})

	ip1 := &net.TCPAddr{IP: net.ParseIP("203.0.113.1"), Port: 1}
	ip2 := &net.TCPAddr{IP: net.ParseIP("203.0.113.2"), Port: 2}
	ip3 := &net.TCPAddr{IP: net.ParseIP("203.0.113.3"), Port: 3}
	ip4 := &net.TCPAddr{IP: net.ParseIP("203.0.113.4"), Port: 4}

	lim.allow(ip1)
	lim.allow(ip2)
	lim.allow(ip3)
	// Touch ip1 so ip2 becomes LRU.
	lim.allow(ip1)
	// Insert ip4 -> ip2 evicted, ip1 and ip3 preserved.
	lim.allow(ip4)

	lim.mu.Lock()
	tableLen := len(lim.entries)
	_, has1 := lim.entries[netip.MustParsePrefix("203.0.113.1/32")]
	_, has2 := lim.entries[netip.MustParsePrefix("203.0.113.2/32")]
	_, has3 := lim.entries[netip.MustParsePrefix("203.0.113.3/32")]
	_, has4 := lim.entries[netip.MustParsePrefix("203.0.113.4/32")]
	lim.mu.Unlock()

	if tableLen != 3 {
		t.Fatalf("entries len = %d, want 3", tableLen)
	}
	if !has1 || has2 || !has3 || !has4 {
		t.Fatalf("entries presence = (ip1:%v ip2:%v ip3:%v ip4:%v), want (true false true true)", has1, has2, has3, has4)
	}
}

// ── 6. CreateRoom limiter end-to-end in shell() ────────────────────────────

func TestShellCreateRoomRateLimit(t *testing.T) {
	t.Parallel()

	s, err := New(Config{
		HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
		Public:      "tunn.sh",
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	// Replace the interactive TUI with an immediate clean exit so each PTY
	// shell finishes deterministically right after shell() admits/creates.
	s.tea = func(sess ssh.Session) { _ = sess.Exit(0) }

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = s.Close()
		t.Fatalf("net.Listen: %v", err)
	}
	go func() { _ = s.SSH.Serve(s.WrapSSHListener(ln)) }()
	t.Cleanup(func() { _ = s.Close() })

	addr := ln.Addr().String()

	// Pre-create one existing key/room.
	existingSigner, existingKey := mintSigner(t)
	if _, err := s.Mesh.Store.CreateRoom(existingKey); err != nil {
		t.Fatal(err)
	}

	// 1. Unknown key without PTY gets help, exit 0, creates no room, burns no tokens.
	noPtySigner, noPtyKey := mintSigner(t)
	out, _, code := openTUIShell(t, addr, noPtySigner)
	if code != 0 || !strings.Contains(out, "tunn.sh") {
		t.Fatalf("no-PTY unknown key: code=%d out=%q, want 0 + help", code, out)
	}
	if _, ok, _ := s.Mesh.Store.Lookup(noPtyKey); ok {
		t.Fatalf("no-PTY unknown key unexpectedly created a room")
	}

	// 2. Five unknown keys with PTY succeed and create 5 rooms.
	for i := range 5 {
		signer, key := mintSigner(t)
		_, errOut, code := openTUIShellWithPTY(t, addr, signer)
		if code != 0 {
			t.Fatalf("create room %d: code=%d stderr=%q, want 0", i+1, code, errOut)
		}
		if _, ok, _ := s.Mesh.Store.Lookup(key); !ok {
			t.Fatalf("create room %d: key not found in store", i+1)
		}
	}

	// 3. 6th unknown key with PTY from the same IP is rate-limited without creating a room.
	sixthSigner, sixthKey := mintSigner(t)
	_, errOut, code := openTUIShellWithPTY(t, addr, sixthSigner)
	if code != 1 {
		t.Fatalf("6th room creation exit code = %d, want 1", code)
	}
	if !strings.Contains(errOut, "too many rooms created recently") || !strings.Contains(errOut, "\r\n") {
		t.Fatalf("6th room creation stderr = %q, want rate-limit message with CRLF", errOut)
	}
	if _, ok, _ := s.Mesh.Store.Lookup(sixthKey); ok {
		t.Fatalf("6th rate-limited key unexpectedly created a room")
	}

	// 4. Existing key is NEVER rate-limited even after the IP's CreateRoom budget is exhausted.
	_, errOut, code = openTUIShellWithPTY(t, addr, existingSigner)
	if code != 0 {
		t.Fatalf("existing key after CreateRoom exhaustion: code=%d stderr=%q, want 0", code, errOut)
	}
}
