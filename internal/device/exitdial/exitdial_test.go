package exitdial

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/linktest"
)

// --- Shared test helpers ---

func testSignerAndHostKey(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	priv := linktest.TestHostKey(t)
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("NewSignerFromKey: %v", err)
	}
	return signer, linktest.AuthKeyLine(t, priv)
}

func dummyPipeConn() net.Conn {
	c1, c2 := net.Pipe()
	_ = c2.Close()
	return c1
}

func dummyDialChannel(context.Context, *ssh.Client, string, time.Duration) (net.Conn, error) {
	return dummyPipeConn(), nil
}

func dialNodeAsync(ctx context.Context, pool *NodePool, node, port string) <-chan error {
	ch := make(chan error, 1)
	go func() {
		_, err := pool.DialNode(ctx, node, port)
		ch <- err
	}()
	return ch
}

func mustDialNode(t *testing.T, pool *NodePool, node, port string) {
	t.Helper()
	c, err := pool.DialNode(context.Background(), node, port)
	if err != nil {
		t.Fatalf("DialNode(%s, %s): %v", node, port, err)
	}
	_ = c.Close()
}

func requireNodeErr(t *testing.T, err error, wantKind NodeErrorKind) *NodeError {
	t.Helper()
	var ne *NodeError
	if !errors.As(err, &ne) || ne.Kind != wantKind {
		t.Fatalf("err = %v (ne=%+v), want *NodeError{Kind: %v}", err, ne, wantKind)
	}
	return ne
}

func awaitCh[T any](t *testing.T, ch <-chan T, timeout time.Duration, desc string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for %s", desc)
		var zero T
		return zero
	}
}

type stubExitSession struct {
	closed   atomic.Bool
	closedCh chan struct{}
	once     sync.Once
}

func newStubExitSession() *stubExitSession {
	return &stubExitSession{closedCh: make(chan struct{})}
}

func (s *stubExitSession) DialTCP(context.Context, string, uint16) (net.Conn, error) {
	return dummyPipeConn(), nil
}
func (s *stubExitSession) OpenUDPSession() (exit.ExitUDPSession, error) {
	return nil, errors.New("unsupported")
}
func (s *stubExitSession) Close() error {
	s.closed.Store(true)
	s.once.Do(func() { close(s.closedCh) })
	return nil
}
func (s *stubExitSession) Closed() <-chan struct{} { return s.closedCh }

func newExitStubTransport(punchResp link.PunchResp, relayResp link.RelayResp) *linktest.StubRelayTransport {
	return &linktest.StubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			return &linktest.PunchFunc{
				ExchangeFn: func(link.PunchReq) (link.PunchResp, error) { return punchResp, nil },
			}, nil
		},
		RelayFn: func(_ context.Context, req link.RelayReq) (link.RelayResp, error) {
			if !req.Exit {
				return link.RelayResp{}, errors.New("expected req.Exit == true")
			}
			return relayResp, nil
		},
		DialRelayFn: func(context.Context) (link.Duplex, error) {
			return nil, errors.New("central relay must not be called")
		},
	}
}

type testExitServerOpts struct {
	targetPriv   ed25519.PrivateKey
	callerSigner ssh.Signer
	wantToken    string
	requireSNI   bool
	geneveVNI    uint32
}

// startTestExitServer spins up a loopback QUIC exit.Server (optionally wrapped
// in a Geneve bind+QUIC PacketConn when geneveVNI != 0) and returns its UDP port.
func startTestExitServer(t *testing.T, opts testExitServerOpts) int {
	t.Helper()
	cert, err := linktest.SelfSignedCert(opts.targetPriv)
	if err != nil {
		t.Fatalf("SelfSignedCert: %v", err)
	}
	pub := opts.targetPriv.Public().(ed25519.PublicKey)
	baseTLS := &tls.Config{
		Certificates:           []tls.Certificate{cert},
		NextProtos:             []string{link.DirectALPNExit},
		MinVersion:             tls.VersionTLS13,
		SessionTicketsDisabled: true,
	}
	tlsConf := baseTLS
	if opts.requireSNI || opts.wantToken != "" {
		tlsConf = baseTLS.Clone()
		tlsConf.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			tok, _, ok := link.ParseDirectSNI(hello.ServerName)
			if !ok || (opts.wantToken != "" && tok != opts.wantToken) {
				return nil, errors.New("bad token")
			}
			return baseTLS, nil
		}
	}

	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	stop := make(chan struct{})
	var (
		gpc    *linktest.GenevePacketConn
		trConn net.PacketConn = pc
	)
	if opts.geneveVNI != 0 {
		gpc = linktest.NewGenevePacketConn(pc.WriteTo, pc.LocalAddr, stop)
		trConn = gpc
	}
	tr := &quic.Transport{Conn: trConn}
	ln, err := tr.Listen(tlsConf, &quic.Config{
		MaxIncomingStreams:      128,
		EnableDatagrams:         true,
		DisablePathMTUDiscovery: true,
		InitialPacketSize:       1200,
	})
	if err != nil {
		close(stop)
		_ = tr.Close()
		if gpc != nil {
			_ = gpc.Close()
		}
		_ = pc.Close()
		t.Fatalf("quic Listen: %v", err)
	}

	callerWire := opts.callerSigner.PublicKey().Marshal()
	callerFP := ssh.FingerprintSHA256(opts.callerSigner.PublicKey())
	exitSrv := &exit.Server{}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		close(stop)
		_ = ln.Close()
		_ = tr.Close()
		if gpc != nil {
			_ = gpc.Close()
		}
		_ = pc.Close()
	})

	go func() {
		for {
			sc, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			go func(sc *quic.Conn) {
				st0, err := sc.AcceptStream(ctx)
				if err != nil {
					_ = sc.CloseWithError(0, "")
					return
				}
				exitSrv.ServeConn(ctx, sc, st0, exit.ServeOptions{
					PrefaceTimeout: 5 * time.Second,
					HostPub:        pub,
					AuthAndRegister: func(pubKeyWire []byte, fp string, _ *quic.Conn, _ func()) bool {
						return bytes.Equal(pubKeyWire, callerWire) && fp == callerFP
					},
				})
			}(sc)
		}
	}()

	if gpc != nil {
		go serveGeneveExitLoop(pc, gpc, opts.geneveVNI)
	}
	return pc.LocalAddr().(*net.UDPAddr).Port
}

func serveGeneveExitLoop(pc net.PacketConn, gpc *linktest.GenevePacketConn, wantVNI uint32) {
	buf := make([]byte, 65535)
	var nonce [link.GeneveNonceLen]byte
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		raw := buf[:n]
		et, gotVNI, ok := link.ParseGeneveHeader(raw)
		if !ok {
			continue
		}
		switch et {
		case link.GeneveProtoControl:
			payload := raw[link.GeneveHeaderLen:]
			if len(payload) == 0 {
				continue
			}
			switch payload[0] {
			case link.GeneveBindReq:
				if _, ok := link.DecodeGeneveBindReq(payload); ok {
					_, _ = pc.WriteTo(link.EncodeGeneveBindChallenge(gotVNI, nonce), addr)
				}
			case link.GeneveBindAnswer:
				if got, _, ok := link.DecodeGeneveBindAnswer(payload); ok && got == nonce {
					_, _ = pc.WriteTo(link.EncodeGeneveBindAck(gotVNI), addr)
				}
			}
		case link.GeneveProtoQUIC:
			if gotVNI == wantVNI {
				if ap, ok := linktest.UDPAddrPort(addr); ok {
					gpc.Deliver(gotVNI, ap, raw[link.GeneveHeaderLen:])
				}
			}
		}
	}
}

// startTestSSHServer starts a loopback SSH server accepting connections with
// any public key. When onChannel is nil, incoming NewChannel notifications are
// drained without answering (simulating a silent/half-open SSH peer).
func startTestSSHServer(t *testing.T, hostSigner ssh.Signer, onChannel func(ssh.NewChannel)) (string, func()) {
	t.Helper()
	if hostSigner == nil {
		hostSigner, _ = testSignerAndHostKey(t)
	}
	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
			return &ssh.Permissions{}, nil
		},
	}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}

	var (
		mu     sync.Mutex
		conns  []net.Conn
		closed bool
		wg     sync.WaitGroup
		once   sync.Once
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if closed {
				mu.Unlock()
				_ = c.Close()
				return
			}
			conns = append(conns, c)
			mu.Unlock()
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if onChannel != nil {
						onChannel(nc)
					}
				}
				_ = sc.Wait()
			}(c)
		}
	}()

	closeSrv := func() {
		once.Do(func() {
			mu.Lock()
			closed = true
			active := append([]net.Conn(nil), conns...)
			mu.Unlock()
			_ = ln.Close()
			for _, c := range active {
				_ = c.Close()
			}
			wg.Wait()
		})
	}
	return ln.Addr().String(), closeSrv
}

// dialTestSSHClient connects a real loopback SSH client to startTestSSHServer.
func dialTestSSHClient(t *testing.T, onChannel func(ssh.NewChannel)) (*ssh.Client, func()) {
	t.Helper()
	hostSigner, _ := testSignerAndHostKey(t)
	clientSigner, _ := testSignerAndHostKey(t)
	addr, closeSrv := startTestSSHServer(t, hostSigner, onChannel)

	cConn, err := net.Dial("tcp", addr)
	if err != nil {
		closeSrv()
		t.Fatalf("net.Dial: %v", err)
	}
	sc, chans, reqs, err := ssh.NewClientConn(cConn, "laptop.tunn", &ssh.ClientConfig{
		User:            "tunn",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
		HostKeyCallback: ssh.FixedHostKey(hostSigner.PublicKey()),
	})
	if err != nil {
		_ = cConn.Close()
		closeSrv()
		t.Fatalf("NewClientConn: %v", err)
	}
	cl := ssh.NewClient(sc, chans, reqs)
	var once sync.Once
	return cl, func() {
		once.Do(func() {
			_ = cl.Close()
			_ = cConn.Close()
			closeSrv()
		})
	}
}

// selectiveChannelHandler handles direct-tcpip channels by port: 80 echoes,
// 9999 rejects with ssh.ConnectionFailed, and 8080 stalls (signaling pending8080).
func selectiveChannelHandler(pending8080 chan<- struct{}) func(ssh.NewChannel) {
	return func(nc ssh.NewChannel) {
		if nc.ChannelType() != "direct-tcpip" {
			_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
			return
		}
		var req struct {
			Host       string
			Port       uint32
			OriginAddr string
			OriginPort uint32
		}
		if err := ssh.Unmarshal(nc.ExtraData(), &req); err != nil {
			_ = nc.Reject(ssh.Prohibited, "bad payload")
			return
		}
		switch req.Port {
		case 80:
			ch, chReqs, err := nc.Accept()
			if err != nil {
				return
			}
			go ssh.DiscardRequests(chReqs)
			go func() {
				defer ch.Close()
				_, _ = io.Copy(ch, ch)
			}()
		case 9999:
			_ = nc.Reject(ssh.ConnectionFailed, "connection refused")
		case 8080:
			if pending8080 != nil {
				select {
				case pending8080 <- struct{}{}:
				default:
				}
			}
		default:
			_ = nc.Reject(ssh.ConnectionFailed, "refused")
		}
	}
}

type blockingNodeDialer struct {
	mu      sync.Mutex
	started chan string
	errs    map[string]error
}

func newBlockingNodeDialer() *blockingNodeDialer {
	return &blockingNodeDialer{started: make(chan string, 16), errs: map[string]error{}}
}

func (b *blockingNodeDialer) Dial(ctx context.Context, node string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
	b.started <- node
	<-ctx.Done()
	err := ctx.Err()
	b.mu.Lock()
	b.errs[node] = err
	b.mu.Unlock()
	return nil, nil, err
}

func (b *blockingNodeDialer) errFor(node string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.errs[node]
}

type funcDialer func(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error)

func (f funcDialer) Dial(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error) {
	return f(ctx, node, hostKey)
}

type rawFuncDialer struct {
	dial    func(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error)
	dialRaw func(ctx context.Context, node string) (net.Conn, error)
}

func (r *rawFuncDialer) Dial(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error) {
	if r.dial == nil {
		return nil, nil, errors.New("unexpected Dial call")
	}
	return r.dial(ctx, node, hostKey)
}

func (r *rawFuncDialer) DialRaw(ctx context.Context, node string) (net.Conn, error) {
	if r.dialRaw == nil {
		return nil, errors.New("unexpected DialRaw call")
	}
	return r.dialRaw(ctx, node)
}

type closeTrackingConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *closeTrackingConn) Close() error { c.closed.Store(true); return c.Conn.Close() }

type closeTrackingDuplex struct {
	*net.TCPConn
	closed atomic.Bool
}

func (c *closeTrackingDuplex) Close() error { c.closed.Store(true); return c.TCPConn.Close() }

// --- NodePool & Dialer tests ---

// TestNodePoolLifecycleCancelsInFlightDial verifies that Reset() and
// UpdateNodes() (for removed or key-rotated nodes) never block behind stalled
// 15s node dials and immediately cancel their contexts.
func TestNodePoolLifecycleCancelsInFlightDial(t *testing.T) {
	t.Parallel()
	_, hk1 := testSignerAndHostKey(t)
	_, hk2 := testSignerAndHostKey(t)

	for _, tc := range []struct {
		name    string
		initial []NodeEntry
		targets []string
		trigger func(p *NodePool)
	}{
		{
			name:    "reset",
			initial: []NodeEntry{{Name: "laptop", HostKey: hk1}},
			targets: []string{"laptop"},
			trigger: func(p *NodePool) { p.Reset() },
		},
		{
			name:    "update_remove_and_rotate",
			initial: []NodeEntry{{Name: "removed", HostKey: hk1}, {Name: "rotated", HostKey: hk1}},
			targets: []string{"removed", "rotated"},
			trigger: func(p *NodePool) { p.UpdateNodes([]NodeEntry{{Name: "rotated", HostKey: hk2}}) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bd := newBlockingNodeDialer()
			pool := NewNodePool(NodePoolConfig{
				Dialer:      bd,
				DialTimeout: func() time.Duration { return 15 * time.Second },
			})
			pool.UpdateNodes(tc.initial)

			errChs := make(map[string]<-chan error, len(tc.targets))
			for _, target := range tc.targets {
				errChs[target] = dialNodeAsync(context.Background(), pool, target, "80")
			}
			for range tc.targets {
				awaitCh(t, bd.started, 2*time.Second, "in-flight dial start")
			}

			start := time.Now()
			tc.trigger(pool)
			if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
				t.Fatalf("%s blocked for %v while dial was in flight, want <500ms", tc.name, elapsed)
			}

			for node, ch := range errChs {
				if err := awaitCh(t, ch, 2*time.Second, "DialNode("+node+")"); !errors.Is(err, context.Canceled) {
					t.Fatalf("DialNode(%s) err = %v, want context.Canceled", node, err)
				}
				if got := bd.errFor(node); !errors.Is(got, context.Canceled) {
					t.Fatalf("dialer(%s) saw err = %v, want context.Canceled", node, got)
				}
			}
		})
	}
}

// TestNodePoolResetRejectsLateDialSuccess verifies that if a dialer ignores
// cancellation and succeeds after Reset() ran, NodePool tears down the stale
// client and returns NodeErrReplaced.
func TestNodePoolResetRejectsLateDialSuccess(t *testing.T) {
	t.Parallel()
	_, hk := testSignerAndHostKey(t)
	cl, cleanup := dialTestSSHClient(t, nil)
	t.Cleanup(cleanup)

	started, proceed := make(chan struct{}), make(chan struct{})
	var released atomic.Bool
	pool := NewNodePool(NodePoolConfig{
		Dialer: funcDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
			close(started)
			<-proceed
			return cl, func() { released.Store(true) }, nil
		}),
	})
	pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk}})

	errCh := dialNodeAsync(context.Background(), pool, "laptop", "80")
	<-started
	pool.Reset()
	close(proceed)

	requireNodeErr(t, awaitCh(t, errCh, 2*time.Second, "DialNode"), NodeErrReplaced)
	if !released.Load() {
		t.Fatal("expected late dial's release func to be called after Reset()")
	}
}

// TestDialSSHChannelTargetsLocalhost verifies that DialSSHChannel opens a
// direct-tcpip channel to "localhost:<port>" (not "127.0.0.1:<port>") so the
// remote node's sshd can reach IPv6-only [::1] dev servers as well as IPv4.
func TestDialSSHChannelTargetsLocalhost(t *testing.T) {
	t.Parallel()
	type directReq struct {
		Host       string
		Port       uint32
		OriginAddr string
		OriginPort uint32
	}
	gotCh := make(chan directReq, 1)
	cl, cleanup := dialTestSSHClient(t, func(nc ssh.NewChannel) {
		if nc.ChannelType() != "direct-tcpip" {
			_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
			return
		}
		var req directReq
		if err := ssh.Unmarshal(nc.ExtraData(), &req); err != nil {
			_ = nc.Reject(ssh.Prohibited, "bad payload")
			return
		}
		gotCh <- req
		ch, chReqs, err := nc.Accept()
		if err != nil {
			return
		}
		go ssh.DiscardRequests(chReqs)
		_, _ = ch.Write([]byte("ok"))
		_ = ch.Close()
	})
	defer cleanup()

	conn, err := DialSSHChannel(context.Background(), cl, "5173", 2*time.Second)
	if err != nil {
		t.Fatalf("DialSSHChannel: %v", err)
	}
	defer conn.Close()

	req := awaitCh(t, gotCh, 2*time.Second, "direct-tcpip channel open")
	if req.Host != "localhost" || req.Port != 5173 {
		t.Fatalf("direct-tcpip target = %s:%d, want localhost:5173", req.Host, req.Port)
	}
	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(got) != "ok" {
		t.Fatalf("channel payload = %q, want %q", string(got), "ok")
	}
}

// TestDialSSHChannelRespectsTimeout verifies that DialSSHChannel bounds
// cl.DialContext on a half-open SSH connection (one that never answers
// direct-tcpip channel opens) rather than hanging indefinitely.
func TestDialSSHChannelRespectsTimeout(t *testing.T) {
	t.Parallel()
	cl, cleanup := dialTestSSHClient(t, nil)
	defer cleanup()

	const bound = 150 * time.Millisecond
	start := time.Now()
	conn, err := DialSSHChannel(context.Background(), cl, "8080", bound)
	elapsed := time.Since(start)
	if conn != nil {
		_ = conn.Close()
		t.Fatal("DialSSHChannel succeeded against silent SSH server, want timeout error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DialSSHChannel err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("DialSSHChannel took %v, want ~%v", elapsed, bound)
	}
}

// TestNodePoolDialChannelTimeoutEvictsClient verifies that when opening a
// channel on a pooled SSH client times out, NodePool returns NodeErrChannel
// promptly and evicts the wedged client.
func TestNodePoolDialChannelTimeoutEvictsClient(t *testing.T) {
	t.Parallel()
	_, hk := testSignerAndHostKey(t)
	cl, cleanup := dialTestSSHClient(t, nil)
	t.Cleanup(cleanup)

	var released atomic.Bool
	const bound = 150 * time.Millisecond
	pool := NewNodePool(NodePoolConfig{
		Dialer: funcDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
			return cl, func() { released.Store(true) }, nil
		}),
		DialTimeout: func() time.Duration { return bound },
	})
	pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk}})

	start := time.Now()
	_, err := pool.DialNode(context.Background(), "laptop", "8080")
	elapsed := time.Since(start)
	requireNodeErr(t, err, NodeErrChannel)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DialNode err = %v, want wrapped context.DeadlineExceeded", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("DialNode took %v, want ~%v", elapsed, bound)
	}
	if !released.Load() {
		t.Fatal("expected timed-out SSH client to be evicted and released")
	}
}

// TestMapExitDialError verifies that typed dial.ErrNoDirectPath (direct or
// wrapped) is classified as exit.ErrUDPBlocked, while other errors are left
// untouched.
func TestMapExitDialError(t *testing.T) {
	t.Parallel()
	if got := MapExitDialError(nil); got != nil {
		t.Fatalf("MapExitDialError(nil) = %v, want nil", got)
	}
	if got := MapExitDialError(dial.ErrNoDirectPath); !errors.Is(got, exit.ErrUDPBlocked) {
		t.Fatalf("MapExitDialError(ErrNoDirectPath) = %v, want errors.Is(exit.ErrUDPBlocked)", got)
	}
	if got := MapExitDialError(fmt.Errorf("race failed: %w", dial.ErrNoDirectPath)); !errors.Is(got, exit.ErrUDPBlocked) {
		t.Fatalf("MapExitDialError(wrapped ErrNoDirectPath) = %v, want errors.Is(exit.ErrUDPBlocked)", got)
	}
	other := errors.New("connection refused")
	if got := MapExitDialError(other); errors.Is(got, exit.ErrUDPBlocked) || got != other {
		t.Fatalf("MapExitDialError(other) = %v, want %v (not ErrUDPBlocked)", got, other)
	}
}

// TestNodePoolConcurrentWaiterDoesNotRedialAfterEviction verifies that when
// UpdateNodes (remove or host-key rotate) or Close() tombstones a nodeState
// while a second caller is waiting on <-done, the waiter returns
// NodeErrReplaced promptly without starting a new dial using the old key.
func TestNodePoolConcurrentWaiterDoesNotRedialAfterEviction(t *testing.T) {
	t.Parallel()
	_, hk1 := testSignerAndHostKey(t)
	_, hk2 := testSignerAndHostKey(t)

	for _, tc := range []struct {
		name  string
		evict func(p *NodePool)
	}{
		{"update_remove", func(p *NodePool) { p.UpdateNodes(nil) }},
		{"update_rotate_key", func(p *NodePool) { p.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk2}}) }},
		{"pool_close", func(p *NodePool) { p.Close() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var dialCalls atomic.Int32
				started := make(chan struct{}, 2)
				pool := NewNodePool(NodePoolConfig{
					Dialer: funcDialer(func(ctx context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
						dialCalls.Add(1)
						started <- struct{}{}
						<-ctx.Done()
						return nil, nil, ctx.Err()
					}),
					DialTimeout: func() time.Duration { return 15 * time.Second },
				})
				pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk1}})

				err1 := dialNodeAsync(context.Background(), pool, "laptop", "80")
				awaitCh(t, started, 2*time.Second, "first dial start")

				err2 := dialNodeAsync(context.Background(), pool, "laptop", "80")
				synctest.Wait()

				evictStart := time.Now()
				tc.evict(pool)
				if elapsed := time.Since(evictStart); elapsed > 500*time.Millisecond {
					t.Fatalf("eviction blocked for %v, want <500ms", elapsed)
				}

				if err := awaitCh(t, err1, 2*time.Second, "first DialNode"); !errors.Is(err, context.Canceled) {
					t.Fatalf("first DialNode err = %v, want context.Canceled", err)
				}
				requireNodeErr(t, awaitCh(t, err2, 2*time.Second, "waiter DialNode"), NodeErrReplaced)
				if got := dialCalls.Load(); got != 1 {
					t.Fatalf("Dial called %d times, want 1 (waiter must not redial tombstoned nodeState)", got)
				}
			})
		})
	}
}

// TestNodePoolFastPathFailureDoesNotRedialAfterEviction verifies that when a
// fast-path dialChannel fails because UpdateNodes or Close() evicted the node,
// DialNode returns NodeErrReplaced instead of starting a new dial on the dead
// nodeState.
func TestNodePoolFastPathFailureDoesNotRedialAfterEviction(t *testing.T) {
	t.Parallel()
	_, hk1 := testSignerAndHostKey(t)

	for _, tc := range []struct {
		name  string
		evict func(p *NodePool)
	}{
		{"update_remove", func(p *NodePool) { p.UpdateNodes(nil) }},
		{"pool_close", func(p *NodePool) { p.Close() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl, cleanup := dialTestSSHClient(t, nil)
			t.Cleanup(cleanup)

			var dialCalls, chanCalls atomic.Int32
			fastEntered, fastRelease := make(chan struct{}), make(chan struct{})
			pool := NewNodePool(NodePoolConfig{
				Dialer: funcDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
					dialCalls.Add(1)
					return cl, func() {}, nil
				}),
				DialChannel: func(_ context.Context, _ *ssh.Client, _ string, _ time.Duration) (net.Conn, error) {
					if chanCalls.Add(1) == 1 {
						return dummyPipeConn(), nil
					}
					close(fastEntered)
					<-fastRelease
					return nil, errors.New("ssh client closed by eviction")
				},
			})
			pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk1}})

			mustDialNode(t, pool, "laptop", "80")

			errCh := dialNodeAsync(context.Background(), pool, "laptop", "80")
			<-fastEntered
			tc.evict(pool)
			close(fastRelease)

			requireNodeErr(t, awaitCh(t, errCh, 2*time.Second, "fast-path DialNode"), NodeErrReplaced)
			if got := dialCalls.Load(); got != 1 {
				t.Fatalf("Dial called %d times, want 1 (must not redial tombstoned nodeState)", got)
			}
		})
	}
}

// TestNodePoolAlreadyCancelledContextDoesNotEvictHealthyClient verifies that
// calling DialNode with an already-cancelled context returns context.Canceled
// without evicting a healthy pooled SSH client.
func TestNodePoolAlreadyCancelledContextDoesNotEvictHealthyClient(t *testing.T) {
	t.Parallel()
	_, hk := testSignerAndHostKey(t)
	cl, cleanup := dialTestSSHClient(t, nil)
	t.Cleanup(cleanup)

	var dialCalls atomic.Int32
	var released atomic.Bool
	pool := NewNodePool(NodePoolConfig{
		Dialer: funcDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
			dialCalls.Add(1)
			return cl, func() { released.Store(true) }, nil
		}),
		DialChannel: func(ctx context.Context, _ *ssh.Client, _ string, _ time.Duration) (net.Conn, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return dummyPipeConn(), nil
		},
	})
	pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk}})
	mustDialNode(t, pool, "laptop", "80")

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := pool.DialNode(cancelledCtx, "laptop", "80"); !errors.Is(err, context.Canceled) {
		t.Fatalf("DialNode(cancelledCtx) err = %v, want context.Canceled", err)
	}
	if released.Load() {
		t.Fatal("already-cancelled ctx evicted healthy pooled client")
	}

	mustDialNode(t, pool, "laptop", "80")
	if got := dialCalls.Load(); got != 1 {
		t.Fatalf("Dial called %d times, want 1 (healthy client should have been reused)", got)
	}
}

// TestNodePoolPort22RoutesToDialRaw verifies that port "22" routes directly to
// RawNodeDialer.DialRaw without invoking Dial/DialChannel or populating the SSH
// client pool, while non-22 ports still use pooled Dial + DialChannel.
func TestNodePoolPort22RoutesToDialRaw(t *testing.T) {
	t.Parallel()
	_, hk := testSignerAndHostKey(t)
	cl, cleanup := dialTestSSHClient(t, nil)
	t.Cleanup(cleanup)

	var dialCalls, rawCalls, chanCalls atomic.Int32
	var rawNode atomic.Value
	pipeWith := func(msg string) net.Conn {
		c1, c2 := net.Pipe()
		go func() { _, _ = c2.Write([]byte(msg)); _ = c2.Close() }()
		return c1
	}

	pool := NewNodePool(NodePoolConfig{
		Dialer: &rawFuncDialer{
			dial: func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
				dialCalls.Add(1)
				return cl, func() {}, nil
			},
			dialRaw: func(_ context.Context, node string) (net.Conn, error) {
				rawCalls.Add(1)
				rawNode.Store(node)
				return pipeWith("SSH-2.0-inner\r\n"), nil
			},
		},
		DialChannel: func(_ context.Context, _ *ssh.Client, port string, _ time.Duration) (net.Conn, error) {
			chanCalls.Add(1)
			return pipeWith("chan:" + port), nil
		},
	})
	pool.UpdateNodes([]NodeEntry{{Name: "workstation-a", HostKey: hk}})

	// Port 22 must go through DialRaw and not populate the SSH client pool.
	conn22, err := pool.DialNode(context.Background(), "workstation-a.tunn", "22")
	if err != nil {
		t.Fatalf("DialNode(port 22): %v", err)
	}
	buf := make([]byte, 32)
	n, _ := conn22.Read(buf)
	_ = conn22.Close()
	if got := string(buf[:n]); got != "SSH-2.0-inner\r\n" {
		t.Fatalf("port 22 banner = %q, want %q", got, "SSH-2.0-inner\r\n")
	}
	if rawCalls.Load() != 1 || dialCalls.Load() != 0 || chanCalls.Load() != 0 {
		t.Fatalf("counts after port 22: raw=%d dial=%d chan=%d, want 1/0/0", rawCalls.Load(), dialCalls.Load(), chanCalls.Load())
	}
	if got, _ := rawNode.Load().(string); got != "workstation-a" {
		t.Fatalf("DialRaw node = %q, want %q", got, "workstation-a")
	}
	pool.mu.Lock()
	ns := pool.nodes["workstation-a"]
	pool.mu.Unlock()
	if ns.current() != nil {
		t.Fatal("port 22 dial unexpectedly populated pooled *ssh.Client")
	}

	// Non-22 port must use pooled Dial + DialChannel.
	conn8080, err := pool.DialNode(context.Background(), "workstation-a", "8080")
	if err != nil {
		t.Fatalf("DialNode(port 8080): %v", err)
	}
	n, _ = conn8080.Read(buf)
	_ = conn8080.Close()
	if got := string(buf[:n]); got != "chan:8080" {
		t.Fatalf("port 8080 payload = %q, want %q", got, "chan:8080")
	}
	if rawCalls.Load() != 1 || dialCalls.Load() != 1 || chanCalls.Load() != 1 {
		t.Fatalf("counts after port 8080: raw=%d dial=%d chan=%d, want 1/1/1", rawCalls.Load(), dialCalls.Load(), chanCalls.Load())
	}
}

// TestNodePoolPort22UnknownAndMissingHostKey verifies that port "22" preserves
// unknown-node and missing-host-key validation before calling DialRaw.
func TestNodePoolPort22UnknownAndMissingHostKey(t *testing.T) {
	t.Parallel()
	var rawCalls atomic.Int32
	pool := NewNodePool(NodePoolConfig{
		Dialer: &rawFuncDialer{
			dialRaw: func(_ context.Context, _ string) (net.Conn, error) {
				rawCalls.Add(1)
				return nil, errors.New("should not be called")
			},
		},
	})
	pool.UpdateNodes([]NodeEntry{{Name: "unpinned-node", HostKey: ""}})

	_, err := pool.DialNode(context.Background(), "missing-node", "22")
	requireNodeErr(t, err, NodeErrUnknown)
	_, err = pool.DialNode(context.Background(), "unpinned-node", "22")
	requireNodeErr(t, err, NodeErrNoHostKey)
	if rawCalls.Load() != 0 {
		t.Fatalf("DialRaw called %d times, want 0", rawCalls.Load())
	}
}

type port22LifecycleCase struct {
	name     string
	trigger  func(p *NodePool)
	redialOK bool
}

func port22LifecycleCases(hk2 string) []port22LifecycleCase {
	return []port22LifecycleCase{
		{name: "reset", trigger: func(p *NodePool) { p.Reset() }, redialOK: true},
		{name: "close", trigger: func(p *NodePool) { p.Close() }},
		{name: "update_remove", trigger: func(p *NodePool) { p.UpdateNodes(nil) }},
		{name: "update_rotate_key", trigger: func(p *NodePool) { p.UpdateNodes([]NodeEntry{{Name: "workstation-a", HostKey: hk2}}) }, redialOK: true},
	}
}

// TestNodePoolPort22LifecycleCancelsInFlightRawDial verifies that Reset(),
// Close(), and UpdateNodes() (removal or host-key rotation) promptly cancel an
// in-flight port "22" raw dial and return NodeErrReplaced.
func TestNodePoolPort22LifecycleCancelsInFlightRawDial(t *testing.T) {
	t.Parallel()
	_, hk1 := testSignerAndHostKey(t)
	_, hk2 := testSignerAndHostKey(t)

	for _, tc := range port22LifecycleCases(hk2) {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{}, 2)
			var blockFirst atomic.Bool
			blockFirst.Store(true)
			pool := NewNodePool(NodePoolConfig{
				Dialer: &rawFuncDialer{
					dialRaw: func(ctx context.Context, _ string) (net.Conn, error) {
						if blockFirst.Swap(false) {
							started <- struct{}{}
							<-ctx.Done()
							return nil, ctx.Err()
						}
						return dummyPipeConn(), nil
					},
				},
				DialTimeout: func() time.Duration { return 15 * time.Second },
			})
			pool.UpdateNodes([]NodeEntry{{Name: "workstation-a", HostKey: hk1}})

			errCh := dialNodeAsync(context.Background(), pool, "workstation-a", "22")
			awaitCh(t, started, 2*time.Second, "DialRaw start")

			trigStart := time.Now()
			tc.trigger(pool)
			if elapsed := time.Since(trigStart); elapsed > 500*time.Millisecond {
				t.Fatalf("%s blocked for %v while DialRaw was in flight, want <500ms", tc.name, elapsed)
			}

			requireNodeErr(t, awaitCh(t, errCh, 2*time.Second, "in-flight DialRaw"), NodeErrReplaced)
			if tc.redialOK {
				mustDialNode(t, pool, "workstation-a", "22")
			}
		})
	}
}

// TestNodePoolPort22RejectsLateRawConn verifies that if DialRaw ignores
// cancellation and returns a connection after Reset/Close/UpdateNodes, NodePool
// closes the late connection and returns NodeErrReplaced.
func TestNodePoolPort22RejectsLateRawConn(t *testing.T) {
	t.Parallel()
	_, hk1 := testSignerAndHostKey(t)
	_, hk2 := testSignerAndHostKey(t)

	for _, tc := range port22LifecycleCases(hk2) {
		t.Run(tc.name, func(t *testing.T) {
			started, proceed := make(chan struct{}), make(chan struct{})
			c1, c2 := net.Pipe()
			t.Cleanup(func() { _ = c2.Close() })
			tracked := &closeTrackingConn{Conn: c1}

			pool := NewNodePool(NodePoolConfig{
				Dialer: &rawFuncDialer{
					dialRaw: func(_ context.Context, _ string) (net.Conn, error) {
						close(started)
						<-proceed
						return tracked, nil
					},
				},
			})
			pool.UpdateNodes([]NodeEntry{{Name: "workstation-a", HostKey: hk1}})

			errCh := dialNodeAsync(context.Background(), pool, "workstation-a", "22")
			<-started
			tc.trigger(pool)
			close(proceed)

			requireNodeErr(t, awaitCh(t, errCh, 2*time.Second, "late DialNode"), NodeErrReplaced)
			if !tracked.closed.Load() {
				t.Fatal("expected late-returned raw conn to be closed")
			}
		})
	}
}

// TestNodePoolPort22CallerCancelReturnsDialError verifies that cancelling the
// caller's context during a port "22" raw dial returns NodeErrDial wrapping
// context.Canceled.
func TestNodePoolPort22CallerCancelReturnsDialError(t *testing.T) {
	t.Parallel()
	_, hk := testSignerAndHostKey(t)
	started := make(chan struct{})
	pool := NewNodePool(NodePoolConfig{
		Dialer: &rawFuncDialer{
			dialRaw: func(ctx context.Context, _ string) (net.Conn, error) {
				close(started)
				<-ctx.Done()
				return nil, ctx.Err()
			},
		},
		DialTimeout: func() time.Duration { return 15 * time.Second },
	})
	pool.UpdateNodes([]NodeEntry{{Name: "workstation-a", HostKey: hk}})

	ctx, cancel := context.WithCancel(context.Background())
	errCh := dialNodeAsync(ctx, pool, "workstation-a", "22")
	<-started
	cancel()

	err := awaitCh(t, errCh, 2*time.Second, "DialNode after caller cancel")
	requireNodeErr(t, err, NodeErrDial)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("DialNode err = %v, want wrapped context.Canceled", err)
	}
}

// TestNodePoolPort22ConcurrentDialsRunInParallel verifies that concurrent port
// "22" dials to the same node execute concurrently without blocking each other.
func TestNodePoolPort22ConcurrentDialsRunInParallel(t *testing.T) {
	t.Parallel()
	_, hk := testSignerAndHostKey(t)

	const n = 3
	var entered atomic.Int32
	allEntered := make(chan struct{})
	pool := NewNodePool(NodePoolConfig{
		Dialer: &rawFuncDialer{
			dialRaw: func(_ context.Context, _ string) (net.Conn, error) {
				if entered.Add(1) == n {
					close(allEntered)
				}
				select {
				case <-allEntered:
				case <-time.After(2 * time.Second):
					return nil, errors.New("concurrent port 22 dials serialized")
				}
				return dummyPipeConn(), nil
			},
		},
	})
	pool.UpdateNodes([]NodeEntry{{Name: "workstation-a", HostKey: hk}})

	errs := make(chan error, n)
	for range n {
		go func() {
			conn, err := pool.DialNode(context.Background(), "workstation-a", "22")
			if conn != nil {
				_ = conn.Close()
			}
			errs <- err
		}()
	}
	for i := range n {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent DialNode(port 22) #%d: %v", i, err)
		}
	}
}

// TestNodePoolPort22FallbackWithoutRawNodeDialer verifies that when the
// configured NodeDialer does not implement RawNodeDialer, port "22" falls back
// to the pooled Dial + DialChannel path.
func TestNodePoolPort22FallbackWithoutRawNodeDialer(t *testing.T) {
	t.Parallel()
	_, hk := testSignerAndHostKey(t)
	cl, cleanup := dialTestSSHClient(t, nil)
	t.Cleanup(cleanup)

	var dialCalls, chanCalls atomic.Int32
	pool := NewNodePool(NodePoolConfig{
		Dialer: funcDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
			dialCalls.Add(1)
			return cl, func() {}, nil
		}),
		DialChannel: func(_ context.Context, _ *ssh.Client, port string, _ time.Duration) (net.Conn, error) {
			chanCalls.Add(1)
			if port != "22" {
				return nil, fmt.Errorf("unexpected port %q", port)
			}
			return dummyPipeConn(), nil
		},
	})
	pool.UpdateNodes([]NodeEntry{{Name: "workstation-a", HostKey: hk}})

	mustDialNode(t, pool, "workstation-a", "22")
	if dialCalls.Load() != 1 || chanCalls.Load() != 1 {
		t.Fatalf("fallback counts: dial=%d chan=%d, want 1/1", dialCalls.Load(), chanCalls.Load())
	}
}

func TestDialerReportsRelayHostAndExternalRelayCandidateBypassIPs(t *testing.T) {
	t.Parallel()
	relayHostIP := netip.MustParseAddr("198.51.100.10")
	extRelayIP := netip.MustParseAddr("38.55.96.70")
	signer, hk := testSignerAndHostKey(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	var (
		mu   sync.Mutex
		seen = make(map[netip.Addr]bool)
	)
	d := NewDialer(DialerConfig{
		Relay:  "relay.example.test:22",
		Signer: signer,
		ResolveDirect: func(_ context.Context, host string) (netip.Addr, error) {
			if host == "relay.example.test" {
				return relayHostIP, nil
			}
			return netip.Addr{}, errors.New("unexpected host")
		},
		OnBypassIP: func(ip netip.Addr) {
			mu.Lock()
			seen[ip] = true
			done := seen[relayHostIP] && seen[extRelayIP]
			mu.Unlock()
			if done {
				cancel()
			}
		},
		NewTransport: func(relayssh.RelayClientConfig) link.RelayTransport {
			return newExitStubTransport(
				link.PunchResp{OK: true, HostKey: hk},
				link.RelayResp{
					OK: true,
					Relays: []link.RelayOffer{{
						Name:          "cn2-relay",
						VNI:           7,
						Token:         "tok",
						TargetHostKey: hk,
						PunchToken:    "punch-tok",
						Amp:           true,
						Candidates:    []link.Candidate{{Type: "host", Host: extRelayIP.String(), Port: 41641}},
					}},
				},
			)
		},
	})

	// Run DialExit end-to-end through dial.DialExitQUIC: ctx cancels as soon as
	// both cfg.Relay's resolved IP and the external relay candidate IP are
	// reported via OnBypassIP.
	_, _ = d.DialExit(ctx, exit.ExitNode{Name: "rig"})

	mu.Lock()
	gotRelayHost, gotExtRelay := seen[relayHostIP], seen[extRelayIP]
	mu.Unlock()
	if !gotRelayHost || !gotExtRelay {
		t.Fatalf("OnBypassIP missing expected IPs: relay=%v ext=%v (seen=%v)", gotRelayHost, gotExtRelay, seen)
	}

	// IP-literal cfg.Relay must also be reported even when ResolveDirect is nil.
	literalRelayIP := netip.MustParseAddr("203.0.113.55")
	var gotLiteral netip.Addr
	dLit := NewDialer(DialerConfig{
		Relay:      literalRelayIP.String() + ":22",
		OnBypassIP: func(ip netip.Addr) { gotLiteral = ip },
	})
	_ = dLit.buildDialConfig(context.Background(), "rig.tunn")
	if gotLiteral != literalRelayIP {
		t.Fatalf("literal cfg.Relay OnBypassIP = %v, want %v", gotLiteral, literalRelayIP)
	}
}

// TestNodePoolChannelRefusalAndCallerCancelKeepClientAlive verifies that
// receiving *ssh.OpenChannelError (ssh.ConnectionFailed) or caller
// context.Canceled during DialNode does not drop/close the pooled *ssh.Client
// or disturb sibling open streams, whereas a dead-transport error (io.EOF)
// drops the stale client and retries once on a fresh dial.
func TestNodePoolChannelRefusalAndCallerCancelKeepClientAlive(t *testing.T) {
	t.Parallel()
	_, hk := testSignerAndHostKey(t)
	pending8080 := make(chan struct{}, 4)
	cl1, cleanup1 := dialTestSSHClient(t, selectiveChannelHandler(pending8080))
	t.Cleanup(cleanup1)
	cl2, cleanup2 := dialTestSSHClient(t, selectiveChannelHandler(nil))
	t.Cleanup(cleanup2)

	var dialCalls atomic.Int32
	var released1 atomic.Bool
	pool := NewNodePool(NodePoolConfig{
		Dialer: funcDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
			if dialCalls.Add(1) == 1 {
				return cl1, func() { released1.Store(true) }, nil
			}
			return cl2, func() {}, nil
		}),
		DialTimeout: func() time.Duration { return 5 * time.Second },
	})
	pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk}})

	// 1. Open a live sibling stream on port 80 and verify round-trip.
	sibling, err := pool.DialNode(context.Background(), "laptop", "80")
	if err != nil {
		t.Fatalf("initial DialNode(80): %v", err)
	}
	defer sibling.Close()

	checkSibling := func(label string) {
		t.Helper()
		payload := []byte("ping-" + label)
		if _, err := sibling.Write(payload); err != nil {
			t.Fatalf("sibling Write after %s: %v", label, err)
		}
		buf := make([]byte, len(payload))
		if _, err := io.ReadFull(sibling, buf); err != nil {
			t.Fatalf("sibling Read after %s: %v", label, err)
		}
		if string(buf) != string(payload) {
			t.Fatalf("sibling echo after %s = %q, want %q", label, buf, payload)
		}
	}
	checkSibling("open")

	// 2. Remote channel refusal (*ssh.OpenChannelError / ssh.ConnectionFailed)
	// must return NodeErrChannel without dropping cl1 or breaking sibling.
	_, err = pool.DialNode(context.Background(), "laptop", "9999")
	requireNodeErr(t, err, NodeErrChannel)
	var openErr *ssh.OpenChannelError
	if !errors.As(err, &openErr) || openErr.Reason != ssh.ConnectionFailed {
		t.Fatalf("DialNode(9999) err = %v, want wrapped *ssh.OpenChannelError(ConnectionFailed)", err)
	}
	if released1.Load() || dialCalls.Load() != 1 {
		t.Fatalf("channel refusal dropped client: released=%v dials=%d", released1.Load(), dialCalls.Load())
	}
	checkSibling("channel-refusal")

	// 3. Caller context cancellation mid-flight during channel open must return
	// NodeErrChannel without dropping cl1 or breaking sibling.
	cancelCtx, cancel := context.WithCancel(context.Background())
	errCh := dialNodeAsync(cancelCtx, pool, "laptop", "8080")
	awaitCh(t, pending8080, 2*time.Second, "port 8080 direct-tcpip open")
	cancel()

	err = awaitCh(t, errCh, 2*time.Second, "DialNode after caller cancel")
	requireNodeErr(t, err, NodeErrChannel)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("DialNode(cancelled) err = %v, want wrapped context.Canceled", err)
	}
	if released1.Load() || dialCalls.Load() != 1 {
		t.Fatalf("caller cancel dropped client: released=%v dials=%d", released1.Load(), dialCalls.Load())
	}
	checkSibling("caller-cancel")

	// 4. Dead SSH transport (cl1 closed externally -> io.EOF / net.ErrClosed
	// while caller ctx is live) must drop cl1 and retry once on cl2.
	_ = cl1.Close()
	mustDialNode(t, pool, "laptop", "80")
	if !released1.Load() || dialCalls.Load() != 2 {
		t.Fatalf("dead transport retry: released=%v dials=%d, want true/2", released1.Load(), dialCalls.Load())
	}
}

// TestNodePoolSingleflightCallerCancelDoesNotAbortWaiter verifies that when
// caller 1 initiates a singleflight node dial and cancels its context while the
// dial is in flight, the shared dial continues for concurrent caller 2.
func TestNodePoolSingleflightCallerCancelDoesNotAbortWaiter(t *testing.T) {
	t.Parallel()
	_, hk := testSignerAndHostKey(t)
	// Must stay outside synctest.Test: real loopback TCP/SSH goroutines cannot live in the bubble.
	cl, cleanup := dialTestSSHClient(t, nil)
	t.Cleanup(cleanup)

	synctest.Test(t, func(t *testing.T) {
		var dialCalls atomic.Int32
		var dialCtxErr atomic.Value
		started, proceed := make(chan struct{}), make(chan struct{})

		pool := NewNodePool(NodePoolConfig{
			Dialer: funcDialer(func(ctx context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
				dialCalls.Add(1)
				close(started)
				select {
				case <-proceed:
					return cl, func() {}, nil
				case <-ctx.Done():
					dialCtxErr.Store(ctx.Err())
					return nil, nil, ctx.Err()
				}
			}),
			DialTimeout: func() time.Duration { return 15 * time.Second },
			DialChannel: dummyDialChannel,
		})
		pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk}})

		ctx1, cancel1 := context.WithCancel(context.Background())
		err1 := dialNodeAsync(ctx1, pool, "laptop", "80")
		<-started

		// Launch caller 2 which coalesces onto caller 1's in-flight dial.
		conn2Ch := make(chan net.Conn, 1)
		err2 := make(chan error, 1)
		go func() {
			c, err := pool.DialNode(context.Background(), "laptop", "80")
			conn2Ch <- c
			err2 <- err
		}()
		synctest.Wait()

		cancel1()
		if err := awaitCh(t, err1, time.Second, "caller 1 cancel"); !errors.Is(err, context.Canceled) {
			t.Fatalf("caller 1 err = %v, want context.Canceled", err)
		}

		synctest.Wait()
		if errVal := dialCtxErr.Load(); errVal != nil {
			t.Fatalf("shared dial context was aborted by caller 1 cancel: %v", errVal)
		}

		close(proceed)
		if err := awaitCh(t, err2, 2*time.Second, "caller 2 completion"); err != nil {
			t.Fatalf("caller 2 err = %v, want nil", err)
		}
		if c := <-conn2Ch; c != nil {
			_ = c.Close()
		}
		if got := dialCalls.Load(); got != 1 {
			t.Fatalf("dialCalls = %d, want 1", got)
		}
	})
}

func TestDialSSHConnDeadlineAndCancel(t *testing.T) {
	t.Parallel()
	signer, _ := testSignerAndHostKey(t)
	auth := &ssh.ClientConfig{
		User:            "tunn",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.FixedHostKey(signer.PublicKey()),
	}

	for _, tc := range []struct {
		name        string
		timeout     time.Duration
		cancelAfter time.Duration
		wantErr     error
	}{
		{name: "deadline", timeout: 200 * time.Millisecond},
		{name: "cancelled_context", timeout: 10 * time.Second, cancelAfter: 50 * time.Millisecond, wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, remote := net.Pipe()
			t.Cleanup(func() { _ = local.Close(); _ = remote.Close() })

			ctx := context.Background()
			if tc.cancelAfter > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				time.AfterFunc(tc.cancelAfter, cancel)
			}

			errCh := make(chan error, 1)
			go func() {
				_, err := DialSSHConn(ctx, remote, "laptop.tunn", auth, tc.timeout)
				errCh <- err
			}()

			err := awaitCh(t, errCh, 2*time.Second, "DialSSHConn")
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("DialSSHConn err = %v, want %v", err, tc.wantErr)
				}
			} else if err == nil {
				t.Fatal("DialSSHConn succeeded against a silent pipe, want error")
			}

			_ = local.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			_, rerr := local.Read(make([]byte, 1))
			if !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrClosedPipe) {
				t.Fatalf("far end Read err = %v, want io.EOF or io.ErrClosedPipe", rerr)
			}
		})
	}
}

// TestDialerAndNodePoolRejectHostKeyMismatch verifies that inner-node SSH dials
// pin the advertised host key via ssh.FixedHostKey, reject mismatches, close
// the underlying transport connection, and do not cache a client in NodePool.
func TestDialerAndNodePoolRejectHostKeyMismatch(t *testing.T) {
	t.Parallel()
	realHostSigner, realHK := testSignerAndHostKey(t)
	wrongHostSigner, wrongHK := testSignerAndHostKey(t)
	clientSigner, _ := testSignerAndHostKey(t)

	addr, closeSrv := startTestSSHServer(t, realHostSigner, func(nc ssh.NewChannel) {
		_ = nc.Reject(ssh.Prohibited, "test")
	})
	t.Cleanup(closeSrv)

	var (
		mu      sync.Mutex
		tracked []*closeTrackingDuplex
	)
	d := NewDialer(DialerConfig{
		Relay:  "relay.example.test:22",
		Signer: clientSigner,
		Log:    io.Discard,
		ConfigureDial: func(cfg *dial.Config) {
			cfg.StunPrimary, cfg.StunSecondary = "off", "off"
			cfg.DisableMDNS, cfg.DisablePeerRelay, cfg.DisableUpgrade = true, true, true
			cfg.DisablePeerCache, cfg.DisableNATCache = true, true
		},
		NewTransport: func(relayssh.RelayClientConfig) link.RelayTransport {
			return &linktest.StubRelayTransport{
				StartPunchFn: func(context.Context) (link.RelayPunch, error) {
					return nil, errors.New("relay-only test transport")
				},
				DialRelayFn: func(ctx context.Context) (link.Duplex, error) {
					var nd net.Dialer
					raw, err := nd.DialContext(ctx, "tcp", addr)
					if err != nil {
						return nil, err
					}
					td := &closeTrackingDuplex{TCPConn: raw.(*net.TCPConn)}
					mu.Lock()
					tracked = append(tracked, td)
					mu.Unlock()
					return td, nil
				},
			}
		},
	})

	// 1. Direct Dialer.Dial rejects mismatched host key and closes underlying transport.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cl, rel, err := d.Dial(ctx, "laptop", wrongHostSigner.PublicKey())
	if err == nil {
		if cl != nil {
			_ = cl.Close()
		}
		if rel != nil {
			rel()
		}
		t.Fatal("Dialer.Dial succeeded with mismatched host key, want error")
	}
	if !strings.Contains(err.Error(), "host key mismatch") {
		t.Fatalf("Dialer.Dial mismatch err = %v, want host key mismatch", err)
	}
	mu.Lock()
	if len(tracked) != 1 || !tracked[0].closed.Load() {
		mu.Unlock()
		t.Fatalf("underlying transport not closed after mismatch (count=%d)", len(tracked))
	}
	mu.Unlock()

	// 2. Through NodePool, mismatched key yields NodeErrDial, closes transport, and caches nothing.
	pool := NewNodePool(NodePoolConfig{Dialer: d, DialChannel: dummyDialChannel})
	defer pool.Close()
	pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: wrongHK}})

	_, err = pool.DialNode(ctx, "laptop", "80")
	requireNodeErr(t, err, NodeErrDial)
	mu.Lock()
	if len(tracked) != 2 || !tracked[1].closed.Load() {
		mu.Unlock()
		t.Fatalf("NodePool underlying transport not closed after mismatch (count=%d)", len(tracked))
	}
	mu.Unlock()

	// 3. Updating to the matching host key succeeds.
	pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: realHK}})
	mustDialNode(t, pool, "laptop", "80")
}

// TestNodePoolDialTimeoutAndFailureSingleflight verifies that NodePool.DialNode
// enforces DialTimeout against a blocking NodeDialer.Dial and coalesces
// concurrent waiters onto one shared failing dial without redialing.
func TestNodePoolDialTimeoutAndFailureSingleflight(t *testing.T) {
	t.Parallel()

	t.Run("dial_timeout_bounds_blocking_dial", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, hk := testSignerAndHostKey(t)
			pool := NewNodePool(NodePoolConfig{
				Dialer:      newBlockingNodeDialer(),
				DialTimeout: func() time.Duration { return 50 * time.Millisecond },
			})
			defer pool.Close()
			pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk}})

			_, err := pool.DialNode(context.Background(), "laptop", "80")
			requireNodeErr(t, err, NodeErrDial)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("DialNode timeout err = %v, want wrapped DeadlineExceeded", err)
			}
		})
	})

	t.Run("failure_singleflight_coalesces_waiters", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, hk := testSignerAndHostKey(t)
			started, release := make(chan struct{}, 4), make(chan struct{})
			wantErr := errors.New("dial boom")
			var calls, inFlight, maxInFlight atomic.Int32

			pool := NewNodePool(NodePoolConfig{
				Dialer: funcDialer(func(ctx context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
					calls.Add(1)
					cur := inFlight.Add(1)
					for prev := maxInFlight.Load(); cur > prev && !maxInFlight.CompareAndSwap(prev, cur); prev = maxInFlight.Load() {
					}
					defer inFlight.Add(-1)
					started <- struct{}{}
					select {
					case <-release:
						return nil, nil, wantErr
					case <-ctx.Done():
						return nil, nil, ctx.Err()
					}
				}),
				DialTimeout: func() time.Duration { return 5 * time.Second },
			})
			defer pool.Close()
			pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk}})

			err1 := dialNodeAsync(context.Background(), pool, "laptop", "80")
			<-started
			err2 := dialNodeAsync(context.Background(), pool, "laptop", "80")
			synctest.Wait()

			close(release)
			for i, ch := range []<-chan error{err1, err2} {
				err := <-ch
				requireNodeErr(t, err, NodeErrDial)
				if !errors.Is(err, wantErr) {
					t.Fatalf("caller %d err = %v, want wrapped %v", i+1, err, wantErr)
				}
			}
			if calls.Load() != 1 || maxInFlight.Load() != 1 {
				t.Fatalf("calls=%d maxInFlight=%d, want 1/1", calls.Load(), maxInFlight.Load())
			}
		})
	})
}

// TestNodePoolUpdateNodesAndResetIdleClientLifecycle verifies that already-pooled
// idle SSH clients are preserved across unchanged UpdateNodes and closed on
// host-key rotation, node removal, and Reset().
func TestNodePoolUpdateNodesAndResetIdleClientLifecycle(t *testing.T) {
	t.Parallel()
	_, hk1 := testSignerAndHostKey(t)
	_, hk2 := testSignerAndHostKey(t)

	var dialCalls, releaseCalls atomic.Int32
	pool := NewNodePool(NodePoolConfig{
		Dialer: funcDialer(func(context.Context, string, ssh.PublicKey) (*ssh.Client, func(), error) {
			dialCalls.Add(1)
			cl, cleanup := dialTestSSHClient(t, nil)
			return cl, func() { releaseCalls.Add(1); cleanup() }, nil
		}),
		DialChannel: dummyDialChannel,
	})
	defer pool.Close()

	for _, step := range []struct {
		name         string
		action       func()
		wantReleases int32
		wantDials    int32
		wantErrKind  NodeErrorKind
	}{
		{"initial", func() { pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk1}}) }, 0, 1, 0},
		{"unchanged_update", func() { pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk1}}) }, 0, 1, 0},
		{"key_rotation", func() { pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk2}}) }, 1, 2, 0},
		{"reset", func() { pool.Reset() }, 2, 3, 0},
		{"remove", func() { pool.UpdateNodes(nil) }, 3, 3, NodeErrUnknown},
	} {
		step.action()
		if got := releaseCalls.Load(); got != step.wantReleases {
			t.Fatalf("%s: releases = %d, want %d", step.name, got, step.wantReleases)
		}
		if step.wantErrKind != 0 {
			_, err := pool.DialNode(context.Background(), "laptop", "80")
			requireNodeErr(t, err, step.wantErrKind)
		} else {
			mustDialNode(t, pool, "laptop", "80")
		}
		if got := dialCalls.Load(); got != step.wantDials {
			t.Fatalf("%s: dials = %d, want %d", step.name, got, step.wantDials)
		}
	}
}

// TestNodePoolSyncExit verifies all SyncExit branches: nil/empty no-op,
// unchanged key preservation, rotated key clear, unpinned key clear, and
// removed node clear.
func TestNodePoolSyncExit(t *testing.T) {
	t.Parallel()
	_, hk1 := testSignerAndHostKey(t)
	_, hk2 := testSignerAndHostKey(t)

	var (
		mu       sync.Mutex
		sessions []*stubExitSession
	)
	ec := exit.NewClient(exit.ClientConfig{
		Dial: func(context.Context, exit.ExitNode) (exit.DialResult, error) {
			s := newStubExitSession()
			mu.Lock()
			sessions = append(sessions, s)
			mu.Unlock()
			return exit.DialResult{Session: s, PathKind: "direct"}, nil
		},
	})
	defer ec.Close()

	pool := NewNodePool(NodePoolConfig{Dialer: newBlockingNodeDialer()})
	defer pool.Close()

	// Nil client and empty selection are safe no-ops.
	pool.SyncExit(nil)
	pool.SyncExit(ec)

	for _, tc := range []struct {
		name        string
		initialHK   string
		updated     []NodeEntry
		wantCleared bool
	}{
		{"unchanged", hk1, []NodeEntry{{Name: "tokyo-vps", HostKey: hk1}}, false},
		{"unchanged_trailing_newline", hk1, []NodeEntry{{Name: "tokyo-vps", HostKey: hk1 + "\n"}}, false},
		{"rotated_key", hk1, []NodeEntry{{Name: "tokyo-vps", HostKey: hk2}}, true},
		{"unpinned_key", hk2, []NodeEntry{{Name: "tokyo-vps", HostKey: ""}}, true},
		{"removed", hk2, nil, true},
	} {
		pool.UpdateNodes([]NodeEntry{{Name: "tokyo-vps", HostKey: tc.initialHK}})
		if _, err := ec.Select(context.Background(), exit.ExitNode{Name: "tokyo-vps", HostKey: tc.initialHK}); err != nil {
			t.Fatalf("%s Select: %v", tc.name, err)
		}
		mu.Lock()
		s := sessions[len(sessions)-1]
		mu.Unlock()

		pool.UpdateNodes(tc.updated)
		pool.SyncExit(ec)

		wantName := "tokyo-vps"
		if tc.wantCleared {
			wantName = ""
		}
		if ec.SelectedNode().Name != wantName || s.closed.Load() != tc.wantCleared {
			t.Fatalf("%s: node=%q closed=%v, want %q/%v", tc.name, ec.SelectedNode().Name, s.closed.Load(), wantName, tc.wantCleared)
		}
	}
}

// TestNodePoolResetPostRoamDialProceedsWhileOldDialBlocked verifies that if
// Dial 1 blocks briefly ignoring context cancellation across Reset(), a new
// post-Reset() Dial 2 proceeds immediately without waiting on Dial 1 or
// inheriting pre-reset context.Canceled, and Dial 1 finishing later neither
// clobbers Dial 2's pooled client nor leaks a late SSH client.
func TestNodePoolResetPostRoamDialProceedsWhileOldDialBlocked(t *testing.T) {
	t.Parallel()
	_, hk := testSignerAndHostKey(t)

	for _, lateSuccess := range []bool{false, true} {
		name := "old_dial_returns_canceled"
		if lateSuccess {
			name = "old_dial_returns_late_client"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cl1, cleanup1 := dialTestSSHClient(t, nil)
			t.Cleanup(cleanup1)
			cl2, cleanup2 := dialTestSSHClient(t, nil)
			t.Cleanup(cleanup2)

			dial1Started := make(chan struct{})
			releaseDial1 := make(chan struct{})
			dial1Done := make(chan struct{})
			var dialCalls atomic.Int32
			var released1, released2 atomic.Bool

			pool := NewNodePool(NodePoolConfig{
				Dialer: funcDialer(func(ctx context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
					n := dialCalls.Add(1)
					if n == 1 {
						close(dial1Started)
						<-releaseDial1 // ignores ctx cancel briefly
						defer close(dial1Done)
						if lateSuccess {
							return cl1, func() { released1.Store(true) }, nil
						}
						return nil, nil, ctx.Err()
					}
					return cl2, func() { released2.Store(true) }, nil
				}),
				DialChannel: func(_ context.Context, cl *ssh.Client, _ string, _ time.Duration) (net.Conn, error) {
					if cl != cl2 {
						return nil, errors.New("unexpected ssh client")
					}
					a, b := net.Pipe()
					_ = b.Close()
					return a, nil
				},
			})
			defer pool.Close()
			pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk}})

			// Start Dial 1 and wait until it is blocked inside Dialer.Dial.
			err1Ch := dialNodeAsync(context.Background(), pool, "laptop", "80")
			awaitCh(t, dial1Started, 2*time.Second, "dial 1 start")

			// Roam reset fires while Dial 1 is still blocked.
			pool.Reset()

			// Dial 2 arrives immediately after Reset() while Dial 1 is STILL blocked.
			err2Ch := dialNodeAsync(context.Background(), pool, "laptop", "80")
			if err := awaitCh(t, err2Ch, 500*time.Millisecond, "post-reset Dial 2"); err != nil {
				close(releaseDial1)
				t.Fatalf("post-reset Dial 2 failed while Dial 1 was still blocked: %v", err)
			}
			if got := dialCalls.Load(); got != 2 {
				close(releaseDial1)
				t.Fatalf("dialCalls = %d, want 2 (post-reset Dial 2 did not start fresh dial)", got)
			}

			// Now let old Dial 1 finish.
			close(releaseDial1)
			awaitCh(t, dial1Done, 2*time.Second, "dial 1 finish")
			err1 := awaitCh(t, err1Ch, 2*time.Second, "pre-reset Dial 1")
			if lateSuccess {
				requireNodeErr(t, err1, NodeErrReplaced)
				if !released1.Load() {
					t.Fatal("late Dial 1 release func was not called (leaked SSH client)")
				}
			} else if !errors.Is(err1, context.Canceled) {
				t.Fatalf("pre-reset Dial 1 err = %v, want context.Canceled", err1)
			}

			// Dial 3 must reuse Dial 2's healthy pooled client (not clobbered by Dial 1).
			c3, err := pool.DialNode(context.Background(), "laptop", "80")
			if err != nil {
				t.Fatalf("Dial 3 after old Dial 1 finished: %v", err)
			}
			_ = c3.Close()
			if got := dialCalls.Load(); got != 2 {
				t.Fatalf("dialCalls after Dial 3 = %d, want 2 (Dial 1 clobbered Dial 2 pool state)", got)
			}
			if released2.Load() {
				t.Fatal("Dial 2 healthy client was unexpectedly released")
			}
		})
	}
}
