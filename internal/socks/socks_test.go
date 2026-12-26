package socks

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device"
	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/proxyutil"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/linktest"
)

// SOCKS5 wire constants used by unit tests (RFC 1928 / RFC 1929).
const (
	socksVersion = 0x05
	authVersion  = 0x01
	cmdConnect   = 0x01

	methodNoAuth   = 0x00
	methodUserPass = 0x02
	methodNone     = 0xff

	atypIPv4   = 0x01
	atypDomain = 0x03
	atypIPv6   = 0x04

	repSuccess              = 0x00
	repGeneralFailure       = 0x01
	repConnectionNotAllowed = 0x02
	repNetworkUnreachable   = 0x03
	repHostUnreachable      = 0x04
	repConnectionRefused    = 0x05
	repTTLExpired           = 0x06
	repCommandNotSupported  = 0x07
	repAddrNotSupported     = 0x08
)

func formatBasicProxyAuth(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

// ── test scaffolding ────────────────────────────────────────────────────────

// testSigner is the caller's key: the app's Ed25519 identity, here ephemeral.
func testSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// fakeNode stands in for a node's inner sshd (internal/node): it authorizes one
// caller key, pins its own host key, and serves every direct-tcpip channel by
// dialing the requested loopback address on the node's behalf. It records each
// connection and each channel target so a test can assert pooling and routing.
type fakeNode struct {
	addr        string
	hostKeyLine string

	mu       sync.Mutex
	conns    map[net.Conn]struct{}
	accepted int
	targets  []string
}

func startFakeNode(t *testing.T, authorized ssh.PublicKey) *fakeNode {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{
		ServerVersion: "SSH-2.0-fake-node",
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if !bytes.Equal(key.Marshal(), authorized.Marshal()) {
				return nil, errors.New("key not authorized for this node")
			}
			return nil, nil
		},
	}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fn := &fakeNode{
		addr:        ln.Addr().String(),
		hostKeyLine: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))),
		conns:       map[net.Conn]struct{}{},
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			fn.track(c)
			go fn.serve(c, cfg)
		}
	}()
	return fn
}

func (fn *fakeNode) serve(c net.Conn, cfg *ssh.ServerConfig) {
	sc, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		fn.untrack(c)
		_ = c.Close()
		return
	}
	defer sc.Close()
	defer fn.untrack(c)
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "direct-tcpip" {
			_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
			continue
		}
		var d struct {
			Host     string
			Port     uint32
			OrigHost string
			OrigPort uint32
		}
		if err := ssh.Unmarshal(nc.ExtraData(), &d); err != nil {
			_ = nc.Reject(ssh.ConnectionFailed, "bad direct-tcpip payload")
			continue
		}
		target := net.JoinHostPort(d.Host, strconv.Itoa(int(d.Port)))
		ch, creqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go ssh.DiscardRequests(creqs)
		fn.record(target)
		backend, err := net.DialTimeout("tcp", target, 5*time.Second)
		if err != nil {
			_ = ch.Close()
			continue
		}
		go spliceChannel(ch, backend)
	}
}

func (fn *fakeNode) track(c net.Conn) {
	fn.mu.Lock()
	defer fn.mu.Unlock()
	fn.conns[c] = struct{}{}
	fn.accepted++
}

func (fn *fakeNode) untrack(c net.Conn) {
	fn.mu.Lock()
	defer fn.mu.Unlock()
	delete(fn.conns, c)
}

func (fn *fakeNode) record(target string) {
	fn.mu.Lock()
	defer fn.mu.Unlock()
	fn.targets = append(fn.targets, target)
}

// liveConns is how many SSH connections the node currently holds.
func (fn *fakeNode) liveConns() int {
	fn.mu.Lock()
	defer fn.mu.Unlock()
	return len(fn.conns)
}

// accepts is how many SSH connections the node has accepted in total.
func (fn *fakeNode) accepts() int {
	fn.mu.Lock()
	defer fn.mu.Unlock()
	return fn.accepted
}

// waitLiveConns waits for the node to notice that its connections went away:
// the peer's teardown is asynchronous, so a closed client is only observable
// here once the node's read loop ends.
func waitLiveConns(t *testing.T, fn *fakeNode, want int) {
	t.Helper()
	if fn.liveConns() == want {
		return
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if fn.liveConns() == want {
				return
			}
		case <-timer.C:
			if fn.liveConns() == want {
				return
			}
			t.Fatalf("node holds %d connections after 2s, want %d", fn.liveConns(), want)
		}
	}
}

// channels is the loopback target of every direct-tcpip channel opened.
func (fn *fakeNode) channels() []string {
	fn.mu.Lock()
	defer fn.mu.Unlock()
	return append([]string(nil), fn.targets...)
}

// kill drops every live SSH connection, standing in for a path the network
// tore down while the app was backgrounded.
func (fn *fakeNode) kill() {
	fn.mu.Lock()
	conns := make([]net.Conn, 0, len(fn.conns))
	for c := range fn.conns {
		conns = append(conns, c)
	}
	fn.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// fakeTransport is the relay leg the dial engine races: its punch offers no
// candidates (so the race goes straight to the relay) and its fallback stream
// dials the fake node, exactly as the real relay's direct-tcpip would.
type fakeTransport struct {
	*linktest.StubRelayTransport
	mu    sync.Mutex
	dials int
}

func newFakeTransport(nodeAddr string) *fakeTransport {
	f := &fakeTransport{}
	f.StubRelayTransport = &linktest.StubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			return &linktest.PunchFunc{
				ExchangeFn: func(link.PunchReq) (link.PunchResp, error) {
					return link.PunchResp{OK: false, Error: "no direct link"}, nil
				},
			}, nil
		},
		DialRelayFn: func(context.Context) (link.Duplex, error) {
			f.mu.Lock()
			f.dials++
			f.mu.Unlock()
			c, err := net.Dial("tcp", nodeAddr)
			if err != nil {
				return nil, err
			}
			return c.(*net.TCPConn), nil
		},
	}
	return f
}

// dials counts the fallback streams opened, i.e. the node dials.
func (f *fakeTransport) dialsDone() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dials
}

var testTransport = func(cfg relayssh.RelayClientConfig) link.RelayTransport {
	return relayssh.NewRelayClient(cfg)
}

func newTestDialer(signer ssh.Signer) *exitdial.Dialer {
	return exitdial.NewDialer(exitdial.DialerConfig{
		Relay:  "127.0.0.1:2222",
		User:   "tunn",
		Signer: signer,
		Cache:  device.NewMemStore(),
		NewTransport: func(cfg relayssh.RelayClientConfig) link.RelayTransport {
			return testTransport(cfg)
		},
		NodeDialTimeout: func() time.Duration {
			return nodeDialTimeout
		},
	})
}

// routeRelay points the dial engine at a fake node through a fake relay, so the
// package's real dial path (dial.Dial → SSH handshake) runs with no
// network.
func routeRelay(t *testing.T, nodeAddr string) *fakeTransport {
	t.Helper()
	ft := newFakeTransport(nodeAddr)
	old := testTransport
	testTransport = func(relayssh.RelayClientConfig) link.RelayTransport { return ft }
	t.Cleanup(func() { testTransport = old })
	return ft
}

// startSocks starts a proxy whose traffic is routed through the fake relay and
// which authenticates to the nodes with signer (the key a fake node must have
// authorized). A loopback Relay keeps the dial engine from waiting on a STUN
// gather it never performs.
func startSocks(t *testing.T, signer ssh.Signer, nodes []NodeEntry) *Server {
	t.Helper()
	s, err := Start(Config{
		Dialer: newTestDialer(signer),
		Nodes:  nodes,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// startEcho runs a loopback echo server: the stand-in for an app on a node and
// for an arbitrary internet host.
func startEcho(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(c, c)
				_ = c.Close()
			}()
		}
	}()
	return ln.Addr().String()
}

func startEchoPort(t *testing.T) int {
	t.Helper()
	_, portStr, err := net.SplitHostPort(startEcho(t))
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// startNodeSocks wires a fake node, fake relay, loopback echo server, and
// SOCKS5 proxy pinned to "laptop" for the .tunn routing/reset tests.
func startNodeSocks(t *testing.T) (*Server, *fakeNode, *fakeTransport, ssh.Signer, int) {
	t.Helper()
	signer := testSigner(t)
	port := startEchoPort(t)
	fn := startFakeNode(t, signer.PublicKey())
	ft := routeRelay(t, fn.addr)
	s := startSocks(t, signer, []NodeEntry{{Name: "laptop", HostKey: fn.hostKeyLine}})
	return s, fn, ft, signer, port
}

// spliceChannel pipes an ssh channel to a node-side TCP connection the way
// internal/node's forward does.
func spliceChannel(ch ssh.Channel, c net.Conn) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(c, ch)
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	_, _ = io.Copy(ch, c)
	_ = ch.CloseWrite()
	<-done
	_ = ch.Close()
	_ = c.Close()
}

// ── SOCKS5 client helpers ───────────────────────────────────────────────────

func readFull(t *testing.T, c net.Conn, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := io.ReadFull(c, b); err != nil {
		t.Fatalf("read %d bytes: %v", n, err)
	}
	return b
}

// greet sends the RFC 1928 method list and returns the method the server chose.
func greet(t *testing.T, addr string, methods ...byte) (net.Conn, byte) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Write(append([]byte{socksVersion, byte(len(methods))}, methods...)); err != nil {
		t.Fatalf("write greeting: %v", err)
	}
	rep := readFull(t, c, 2)
	if rep[0] != socksVersion {
		t.Fatalf("greeting version = %#x, want 0x05", rep[0])
	}
	return c, rep[1]
}

// authenticate sends RFC 1929 credentials and returns the status byte.
func authenticate(t *testing.T, c net.Conn, user, pass string) byte {
	t.Helper()
	buf := []byte{authVersion, byte(len(user))}
	buf = append(buf, user...)
	buf = append(buf, byte(len(pass)))
	buf = append(buf, pass...)
	if _, err := c.Write(buf); err != nil {
		t.Fatalf("write auth: %v", err)
	}
	rep := readFull(t, c, 2)
	if rep[0] != authVersion {
		t.Fatalf("auth version = %#x, want 0x01", rep[0])
	}
	return rep[1]
}

// connect sends a CONNECT for host:port and returns the SOCKS5 reply code.
func connect(t *testing.T, c net.Conn, host string, port int) byte {
	t.Helper()
	req := []byte{socksVersion, cmdConnect, 0x00}
	if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
		req = append(req, atypIPv4)
		req = append(req, ip.To4()...)
	} else {
		req = append(req, atypDomain, byte(len(host)))
		req = append(req, host...)
	}
	var p [2]byte
	binary.BigEndian.PutUint16(p[:], uint16(port))
	req = append(req, p[:]...)
	if _, err := c.Write(req); err != nil {
		t.Fatalf("write connect: %v", err)
	}
	rep := readFull(t, c, 10)
	if rep[0] != socksVersion {
		t.Fatalf("reply version = %#x, want 0x05", rep[0])
	}
	if rep[1] != repSuccess {
		// The server closes a failed request; the caller only wants the code.
		_ = c.SetDeadline(time.Now())
	}
	return rep[1]
}

// via is the whole client side: connect to the proxy, authenticate with its
// per-start credentials, and request host:port.
func via(t *testing.T, s *Server, host string, port int) (net.Conn, byte) {
	t.Helper()
	c, method := greet(t, s.Addr(), methodUserPass, methodNoAuth)
	if method != methodUserPass {
		t.Fatalf("server chose method %#x, want 0x02", method)
	}
	if st := authenticate(t, c, s.Username(), s.Password()); st != 0x00 {
		t.Fatalf("auth status = %#x, want 0x00", st)
	}
	return c, connect(t, c, host, port)
}

// echoVia opens host:port through the proxy, writes want and reads the echo
// back.
func echoVia(t *testing.T, s *Server, host string, port int, want string) {
	t.Helper()
	c, rep := via(t, s, host, port)
	if rep != repSuccess {
		t.Fatalf("CONNECT %s:%d reply = %#x, want 0x00", host, port, rep)
	}
	if _, err := c.Write([]byte(want)); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	if err := c.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("read payload: %v", err)
	}
	if string(got) != want {
		t.Fatalf("echo = %q, want %q", got, want)
	}
}

// ── tests ───────────────────────────────────────────────────────────────────

// TestAuthIsMandatory: the no-auth method is refused, a wrong password is
// refused, and the right credentials are accepted.
func TestAuthIsMandatory(t *testing.T) {
	t.Parallel()
	echo := startEcho(t)
	_, portStr, _ := net.SplitHostPort(echo)
	port, _ := strconv.Atoi(portStr)
	s := startSocks(t, testSigner(t), nil)

	t.Run("no-auth method rejected", func(t *testing.T) {
		c, method := greet(t, s.Addr(), methodNoAuth)
		if method != methodNone {
			t.Fatalf("method = %#x, want 0xff (no acceptable methods)", method)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("connection stayed open after a refused greeting: err = %v", err)
		}
	})

	t.Run("wrong password rejected", func(t *testing.T) {
		c, method := greet(t, s.Addr(), methodUserPass)
		if method != methodUserPass {
			t.Fatalf("method = %#x, want 0x02", method)
		}
		if st := authenticate(t, c, s.Username(), "not-the-password"); st != 0x01 {
			t.Fatalf("auth status = %#x, want 0x01", st)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("connection stayed open after a refused auth: err = %v", err)
		}
	})

	t.Run("wrong user rejected", func(t *testing.T) {
		c, _ := greet(t, s.Addr(), methodUserPass)
		if st := authenticate(t, c, "not-the-user", s.Password()); st != 0x01 {
			t.Fatalf("auth status = %#x, want 0x01", st)
		}
	})

	t.Run("right credentials accepted", func(t *testing.T) {
		echoVia(t, s, "127.0.0.1", port, "authenticated\n")
	})
}

// TestCredentialsAreRandomPerStart: each Start mints fresh credentials, so
// another local process cannot ride a listener it did not start.
func TestCredentialsAreRandomPerStart(t *testing.T) {
	t.Parallel()
	a := startSocks(t, testSigner(t), nil)
	b := startSocks(t, testSigner(t), nil)
	for _, s := range []*Server{a, b} {
		if len(s.Username()) != tokenBytes*2 || len(s.Password()) != tokenBytes*2 {
			t.Fatalf("credentials are not %d-byte hex: %q / %q", tokenBytes, s.Username(), s.Password())
		}
		if s.Username() == s.Password() {
			t.Fatal("username and password are identical")
		}
		if !strings.HasPrefix(s.Addr(), "127.0.0.1:") {
			t.Fatalf("addr = %q, want a 127.0.0.1 listener", s.Addr())
		}
	}
	if a.Username() == b.Username() || a.Password() == b.Password() {
		t.Fatal("two Starts minted the same credentials")
	}
}

// TestDirectPassthrough: a non-.tunn host is dialed directly, by IP and by
// domain name.
func TestDirectPassthrough(t *testing.T) {
	t.Parallel()
	echo := startEcho(t)
	_, portStr, _ := net.SplitHostPort(echo)
	port, _ := strconv.Atoi(portStr)
	s := startSocks(t, testSigner(t), nil)

	echoVia(t, s, "127.0.0.1", port, "direct ipv4\n")
	echoVia(t, s, "localhost", port, "direct domain\n")
}

// TestTunnRoutesToNodeLoopback: laptop.tunn:<port> opens a direct-tcpip
// channel to 127.0.0.1:<port> on that node and carries the payload.
func TestTunnRoutesToNodeLoopback(t *testing.T) {
	s, fn, ft, _, port := startNodeSocks(t)
	portStr := strconv.Itoa(port)

	echoVia(t, s, "laptop.tunn", port, "through the node\n")

	if got := fn.channels(); len(got) != 1 || got[0] != net.JoinHostPort("127.0.0.1", portStr) {
		t.Fatalf("node channels = %v, want [127.0.0.1:%s]", got, portStr)
	}
	if ft.dialsDone() != 1 {
		t.Fatalf("node dials = %d, want 1", ft.dialsDone())
	}
}

// TestTunnTargetsRejected: an unknown node, a multi-label name and a bare
// ".tunn" are all refused with host-unreachable, and none of them falls through
// to a direct dial.
func TestTunnTargetsRejected(t *testing.T) {
	signer := testSigner(t)
	fn := startFakeNode(t, signer.PublicKey())
	routeRelay(t, fn.addr)

	cases := map[string]struct {
		nodes   []NodeEntry
		host    string
		wantRep byte
	}{
		"unknown node":     {[]NodeEntry{{Name: "laptop", HostKey: fn.hostKeyLine}}, "ghost.tunn", repHostUnreachable},
		"multi-label name": {[]NodeEntry{{Name: "laptop", HostKey: fn.hostKeyLine}}, "a.b.tunn", repConnectionNotAllowed},
		"bare .tunn":       {[]NodeEntry{{Name: "laptop", HostKey: fn.hostKeyLine}}, ".tunn", repConnectionNotAllowed},
		"no pinned key":    {[]NodeEntry{{Name: "laptop"}}, "laptop.tunn", repHostUnreachable},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			ft := routeRelay(t, fn.addr)
			s := startSocks(t, signer, tc.nodes)
			_, rep := via(t, s, tc.host, 8080)
			if rep != tc.wantRep {
				t.Fatalf("reply = %#x, want %#x", rep, tc.wantRep)
			}
			// The target is refused before any node dial: a bare or malformed
			// room name must never fall through to a direct dial either.
			if got := ft.dialsDone(); got != 0 {
				t.Fatalf("node dials = %d, want 0 (refused before dialing)", got)
			}
		})
	}
}

// TestNodeHostKeyMismatchRejected: a node whose advertised host key is not the
// key its sshd actually presents is refused, so the relay's answer alone cannot
// impersonate a node.
func TestNodeHostKeyMismatchRejected(t *testing.T) {
	signer := testSigner(t)
	fn := startFakeNode(t, signer.PublicKey())
	other := startFakeNode(t, signer.PublicKey())
	ft := routeRelay(t, fn.addr)

	s := startSocks(t, signer, []NodeEntry{{Name: "laptop", HostKey: other.hostKeyLine}})
	_, rep := via(t, s, "laptop.tunn", 8080)
	if rep != repHostUnreachable {
		t.Fatalf("reply = %#x, want 0x04 (host unreachable)", rep)
	}
	// The handshake reached the node but was refused, and nothing is pooled.
	waitLiveConns(t, fn, 0)
	if ft.dialsDone() != 1 {
		t.Fatalf("node dials = %d, want 1", ft.dialsDone())
	}
}

// TestPoolingAndTransparentRedial: two requests reuse one SSH connection, and
// a connection killed underneath the pool is redialed transparently by the next
// request.
func TestPoolingAndTransparentRedial(t *testing.T) {
	s, fn, ft, _, port := startNodeSocks(t)

	echoVia(t, s, "laptop.tunn", port, "first\n")
	echoVia(t, s, "laptop.tunn", port, "second\n")
	if got := ft.dialsDone(); got != 1 {
		t.Fatalf("node dials after two requests = %d, want 1 (pooled)", got)
	}
	if got := fn.accepts(); got != 1 {
		t.Fatalf("node accepted %d SSH connections, want 1 (pooled)", got)
	}

	// The path dies the way a backgrounded app's path does.
	fn.kill()
	echoVia(t, s, "laptop.tunn", port, "after the drop\n")
	if got := ft.dialsDone(); got != 2 {
		t.Fatalf("node dials after the drop = %d, want 2 (redialed)", got)
	}
	if got := fn.accepts(); got != 2 {
		t.Fatalf("node accepted %d SSH connections, want 2 (redialed)", got)
	}
}

// TestUpdateNodes: an unchanged node keeps its pool, a removed node is closed
// and refused, and a re-keyed node drops its pool.
func TestUpdateNodes(t *testing.T) {
	s, fn, ft, signer, port := startNodeSocks(t)

	echoVia(t, s, "laptop.tunn", port, "before the update\n")
	if got := ft.dialsDone(); got != 1 {
		t.Fatalf("node dials = %d, want 1", got)
	}

	// Same name, same key: the pool survives.
	s.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: fn.hostKeyLine}})
	echoVia(t, s, "laptop.tunn", port, "same key\n")
	if got := ft.dialsDone(); got != 1 {
		t.Fatalf("node dials after an unchanged update = %d, want 1 (pool kept)", got)
	}

	// Re-keyed: the old pool is closed at once, and the new pin is enforced.
	other := startFakeNode(t, signer.PublicKey())
	s.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: other.hostKeyLine}})
	waitLiveConns(t, fn, 0)
	if _, rep := via(t, s, "laptop.tunn", port); rep != repHostUnreachable {
		t.Fatalf("reply after a re-key = %#x, want 0x04 while the new pin is unreachable", rep)
	}

	// Removed: nothing is pooled and the name is refused.
	s.UpdateNodes(nil)
	if _, rep := via(t, s, "laptop.tunn", port); rep != repHostUnreachable {
		t.Fatalf("reply after removal = %#x, want 0x04", rep)
	}
}

// TestResetKeepsListener: Reset drops the pooled clients, re-binds the
// listener, and reports the same address when the old port is free, so a
// foreground resume just redials on the web view's configured proxy.
func TestResetKeepsListener(t *testing.T) {
	s, fn, ft, _, port := startNodeSocks(t)

	addr := s.Addr()
	echoVia(t, s, "laptop.tunn", port, "before reset\n")

	got, err := s.Reset()
	if err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if got != addr {
		t.Fatalf("Reset reused %s, want %s", got, addr)
	}
	if s.Addr() != addr {
		t.Fatalf("addr changed across Reset: %s -> %s", addr, s.Addr())
	}
	waitLiveConns(t, fn, 0)
	echoVia(t, s, "laptop.tunn", port, "after reset\n")
	if got := ft.dialsDone(); got != 2 {
		t.Fatalf("node dials after Reset = %d, want 2", got)
	}
}

// TestResetRebindsReclaimedListener: iOS reclaims a suspended process's
// listening socket, so the accept loop dies and the loopback port goes dead.
// Reset must close the stale connections and re-listen on the same port, or the
// browser keeps dialing nothing.
func TestResetRebindsReclaimedListener(t *testing.T) {
	s, _, ft, _, port := startNodeSocks(t)

	addr := s.Addr()
	echoVia(t, s, "laptop.tunn", port, "before the reclaim\n")

	// The reclaim: the listening socket is gone and the accept loop has exited,
	// exactly as a backgrounded app's listener is torn down.
	_ = s.initLn.Close()

	got, err := s.Reset()
	if err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if got != addr {
		t.Fatalf("Reset bound %s, want the reclaimed port %s reused", got, addr)
	}
	if s.Addr() != addr {
		t.Fatalf("Addr = %s, want %s", s.Addr(), addr)
	}
	// It serves new requests on the port the web view is bound to.
	echoVia(t, s, "laptop.tunn", port, "after the reclaim\n")
	if got := ft.dialsDone(); got != 2 {
		t.Fatalf("node dials after Reset = %d, want 2 (redialed)", got)
	}
}

// TestResetFallsBackToFreshPort: when the reclaimed port cannot be rebound (a
// local process grabbed it), Reset binds a fresh ephemeral port and reports it,
// so the caller can re-point the web view instead of dialing a dead address.
func TestResetFallsBackToFreshPort(t *testing.T) {
	s, _, _, _, port := startNodeSocks(t)

	addr := s.Addr()
	// Reclaim the listener, then hold its port so it cannot be rebound.
	_ = s.initLn.Close()
	blocker, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("occupy %s: %v", addr, err)
	}
	defer func() { _ = blocker.Close() }()

	got, err := s.Reset()
	if err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if got == addr {
		t.Fatalf("Reset kept the occupied port %s", addr)
	}
	if !strings.HasPrefix(got, "127.0.0.1:") {
		t.Fatalf("Reset bound %q, want a 127.0.0.1 listener", got)
	}
	if s.Addr() != got {
		t.Fatalf("Addr = %s, want the bound %s", s.Addr(), got)
	}
	echoVia(t, s, "laptop.tunn", port, "on the fresh port\n")
}

// TestResetAfterCloseDoesNotRelisten: a Reset that races Close must not leave a
// listener behind — the server is gone, so it reports an error and nothing is
// listening.
func TestResetAfterCloseDoesNotRelisten(t *testing.T) {
	t.Parallel()
	s := startSocks(t, testSigner(t), nil)
	addr := s.Addr()
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if _, err := s.Reset(); err == nil {
		t.Fatal("Reset after Close returned no error")
	}
	if c, err := net.Dial("tcp", addr); err == nil {
		_ = c.Close()
		t.Fatal("Reset after Close left a listening socket")
	}
}

// TestCloseStopsListener: after Close the loopback port refuses connections.
func TestCloseStopsListener(t *testing.T) {
	t.Parallel()
	s := startSocks(t, testSigner(t), nil)
	addr := s.Addr()
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if c, err := net.Dial("tcp", addr); err == nil {
		_ = c.Close()
		t.Fatal("the proxy still accepts connections after Close")
	}
}

// TestRejectsSelfConnection verifies that SOCKS5 CONNECT to the server's own
// loopback address (127.0.0.1:<port> or localhost:<port>) returns
// repConnectionNotAllowed (0x02) cleanly without looping.
func TestRejectsSelfConnection(t *testing.T) {
	t.Parallel()
	s := startSocks(t, testSigner(t), nil)
	addr := s.Addr()
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("Atoi(%q): %v", portStr, err)
	}

	for _, host := range []string{"127.0.0.1", "localhost", "LOCALHOST.", "sub.localhost", "a.b.LOCALHOST.", "::1", "::ffff:127.0.0.1"} {
		c, m := greet(t, addr, methodUserPass)
		if m != methodUserPass {
			t.Fatalf("greet(%s): method = 0x%02x, want 0x%02x", host, m, methodUserPass)
		}
		if st := authenticate(t, c, s.Username(), s.Password()); st != 0x00 {
			t.Fatalf("auth(%s): status = 0x%02x, want 0x%02x", host, st, 0x00)
		}
		if rep := connect(t, c, host, port); rep != repConnectionNotAllowed {
			t.Errorf("CONNECT %s:%d reply = 0x%02x, want 0x%02x (repConnectionNotAllowed)", host, port, rep, repConnectionNotAllowed)
		}
		_ = c.Close()
	}

	// Numeric port comparison catches non-canonical leading-zero ports (e.g. HTTP CONNECT).
	if !proxyutil.IsSelfTargetAddr("127.0.0.1", "0"+portStr, s.Addr()) {
		t.Errorf("isSelfTarget(127.0.0.1, %q) = false, want true", "0"+portStr)
	}
	if !proxyutil.IsSelfTargetAddr("[::1]", portStr, s.Addr()) {
		t.Errorf("isSelfTarget([::1], %q) = false, want true", portStr)
	}
	if proxyutil.IsSelfTargetAddr("127.0.0.1", strconv.Itoa(port+1), s.Addr()) {
		t.Errorf("isSelfTarget(127.0.0.1, %d) = true, want false", port+1)
	}
}

// TestRejectsEmptySOCKS5Domain verifies that a SOCKS5 CONNECT with a
// zero-length ATYP=0x03 domain (or unsupported ATYP) receives
// repAddrNotSupported (0x08).
func TestRejectsEmptySOCKS5Domain(t *testing.T) {
	t.Parallel()
	s := startSocks(t, testSigner(t), nil)
	addr := s.Addr()

	cases := []struct {
		name string
		req  []byte
	}{
		{
			name: "empty domain",
			req:  []byte{socksVersion, cmdConnect, 0x00, atypDomain, 0x00, 0x00, 80},
		},
		{
			name: "unsupported atyp",
			req:  []byte{socksVersion, cmdConnect, 0x00, 0x09, 0x00, 80},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, m := greet(t, addr, methodUserPass)
			defer c.Close()
			if m != methodUserPass {
				t.Fatalf("greet: method = 0x%02x, want 0x%02x", m, methodUserPass)
			}
			if st := authenticate(t, c, s.Username(), s.Password()); st != 0x00 {
				t.Fatalf("auth: status = 0x%02x, want 0x%02x", st, 0x00)
			}
			if _, err := c.Write(tc.req); err != nil {
				t.Fatalf("write request: %v", err)
			}
			var rep [10]byte
			if _, err := io.ReadFull(c, rep[:]); err != nil {
				t.Fatalf("read reply: %v", err)
			}
			if rep[0] != socksVersion || rep[1] != repAddrNotSupported {
				t.Fatalf("reply = %x, want rep=0x%02x (repAddrNotSupported)", rep[:2], repAddrNotSupported)
			}
		})
	}
}

// TestStartRequiresDialer verifies that Start rejects a nil Config.Dialer.
func TestStartRequiresDialer(t *testing.T) {
	if _, err := Start(Config{}); err == nil {
		t.Fatal("Start(Config{}) = nil, want error for missing Dialer")
	}
}
