package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/node"
	"tunn.sh/internal/server"
	"tunn.sh/internal/testport"
	"tunn.sh/internal/x/link"
	tunndial "tunn.sh/internal/x/link/dial"
)

type e2eRedirectUDPConn struct {
	*net.UDPConn
	echoAddr   *net.UDPAddr
	reportAddr *net.UDPAddr
}

func (c *e2eRedirectUDPConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	return c.UDPConn.WriteTo(p, c.echoAddr)
}

func (c *e2eRedirectUDPConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, addr, err := c.UDPConn.ReadFrom(p)
	if err == nil && c.reportAddr != nil {
		return n, c.reportAddr, nil
	}
	return n, addr, err
}

func startE2EUDPEcho(t *testing.T) (*net.UDPAddr, func()) {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		buf := make([]byte, 65536)
		for {
			n, raddr, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			_, _ = pc.WriteToUDP(buf[:n], raddr)
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr), func() { _ = pc.Close() }
}

func loadSSHSigner(t *testing.T, keyPath string) ssh.Signer {
	t.Helper()
	pemBytes, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.ParsePrivateKey(pemBytes)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (m *directMesh) startExitRoomNode(t *testing.T, rn *roomNode, exitSrv *exit.Server) {
	m.startExitRoomNodeWithNoRelay(t, rn, exitSrv, false)
}

func (m *directMesh) startExitRoomNodeWithNoRelay(t *testing.T, rn *roomNode, exitSrv *exit.Server, noRelay bool) {
	t.Helper()
	rn.cfg = filepath.Join(m.dir, rn.name+"-ssh-config")
	cfg := "Host *\n  IdentityFile " + rn.key + "\n  IdentitiesOnly yes\n" +
		"  StrictHostKeyChecking no\n  UserKnownHostsFile /dev/null\n  LogLevel ERROR\n  BatchMode yes\n  ConnectTimeout 10\n"
	if err := os.WriteFile(rn.cfg, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	rn.cache = filepath.Join(m.dir, "cache-"+rn.name)
	ctx, cancel := context.WithCancel(context.Background())
	rn.cancel = cancel
	rn.done = make(chan struct{})
	go func() {
		_ = node.Run(ctx, node.Config{
			Server:     fmt.Sprintf("127.0.0.1:%d", m.holderPort),
			SSH:        []string{"ssh", "-F", rn.cfg},
			CacheDir:   rn.cache,
			StateDir:   filepath.Join(m.dir, "state-"+rn.name),
			DataDir:    filepath.Join(m.dir, "data-"+rn.name),
			NoRelay:    noRelay,
			Log:        os.Stderr,
			ExitServer: exitSrv,
		})
		close(rn.done)
	}()
	m.waitNode(t, rn.name, true)
	t.Cleanup(func() {
		if rn.cancel == nil {
			return
		}
		rn.cancel()
		select {
		case <-rn.done:
		case <-time.After(5 * time.Second):
		}
	})
}

func waitE2EActiveUDPSessions(t *testing.T, srv *exit.Server, want int) {
	t.Helper()
	waitCond(t, 5*time.Second, fmt.Sprintf("ActiveUDPSessions == %d", want), func() bool {
		return srv.ActiveUDPSessions() == want
	})
}

// forcePeerRelayTransport wraps a real RelayTransport so StartPunch returns an
// unreachable direct candidate (simulating symmetric NAT), allowing tests to
// verify DialExitQUIC falls back to the in-room peer-relay node without using
// the central TCP relay.
type forcePeerRelayTransport struct {
	inner       link.RelayTransport
	deadPort    int
	relayCalled atomic.Bool
	exitReq     atomic.Bool
}

type deadPunch struct {
	inner    link.RelayPunch
	deadPort int
}

func (p *deadPunch) Exchange(req link.PunchReq) (link.PunchResp, error) {
	req.Candidates = []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: p.deadPort}}
	resp, err := p.inner.Exchange(req)
	if err != nil {
		return resp, err
	}
	resp.Candidates = []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: p.deadPort}}
	return resp, nil
}

func (p *deadPunch) Close() error { return p.inner.Close() }

func (f *forcePeerRelayTransport) StartPunch(ctx context.Context) (link.RelayPunch, error) {
	p, err := f.inner.StartPunch(ctx)
	if err != nil {
		return nil, err
	}
	return &deadPunch{inner: p, deadPort: f.deadPort}, nil
}

func (f *forcePeerRelayTransport) Relay(ctx context.Context, req link.RelayReq) (link.RelayResp, error) {
	f.relayCalled.Store(true)
	if req.Exit {
		f.exitReq.Store(true)
	}
	return f.inner.Relay(ctx, req)
}

func (f *forcePeerRelayTransport) RelayStream(ctx context.Context, req link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
	f.relayCalled.Store(true)
	if req.Exit {
		f.exitReq.Store(true)
	}
	if st, ok := f.inner.(link.RelayStreamTransport); ok {
		return st.RelayStream(ctx, req, onOffer)
	}
	resp, err := f.inner.Relay(ctx, req)
	if err == nil && resp.OK && onOffer != nil {
		for _, off := range resp.Relays {
			if !onOffer(off) {
				return link.RelayResp{OK: true}, nil
			}
		}
	}
	return resp, err
}

func (f *forcePeerRelayTransport) DialRelay(ctx context.Context) (link.Duplex, error) {
	return f.inner.DialRelay(ctx)
}

func TestExitUDPDirect(t *testing.T) {
	t.Parallel()
	m := newDirectMesh(t, server.Config{})

	echoAddr, stopEcho := startE2EUDPEcho(t)
	defer stopEcho()
	publicAddr := &net.UDPAddr{IP: net.IPv4(93, 184, 216, 34), Port: 5353}

	exitSrv := &exit.Server{
		ListenUDP: func() (net.PacketConn, error) {
			pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				return nil, err
			}
			return &e2eRedirectUDPConn{
				UDPConn:    pc,
				echoAddr:   echoAddr,
				reportAddr: publicAddr,
			}, nil
		},
	}

	target := m.addRoomNode(t, "exit-direct")
	m.startExitRoomNode(t, target, exitSrv)

	callerSigner := loadSSHSigner(t, m.adminKey)
	pool := &relayssh.RelayPool{}
	defer pool.Close()
	rc := relayssh.NewRelayClient(relayssh.RelayClientConfig{
		Relay:  fmt.Sprintf("127.0.0.1:%d", m.holderPort),
		User:   "admin",
		Target: "exit-direct.tunn",
		Signer: callerSigner,
		Pool:   pool,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	ec, err := tunndial.DialExitQUIC(ctx, tunndial.Config{
		Target:         "exit-direct.tunn",
		StunPrimary:    "off",
		RelayTransport: rc,
	})
	if err != nil {
		t.Fatalf("DialExitQUIC(direct): %v", err)
	}
	defer ec.Close()
	if ec.PathKind != "direct" {
		t.Fatalf("PathKind = %q, want direct", ec.PathKind)
	}

	sess, err := exit.DialSession(ctx, ec.Conn, nil, func(context.Context) ([]ssh.Signer, func(), error) {
		return []ssh.Signer{callerSigner}, func() {}, nil
	})
	if err != nil {
		t.Fatalf("DialSession: %v", err)
	}
	defer sess.Close()
	sess.SetPathKind(ec.PathKind)

	// Private / loopback targets must be dropped silently with 0 NAT sockets opened.
	// Send them on uGuard, then immediately send a valid echo on u as a round-trip
	// fence: by the time the valid echo returns, only u's single NAT socket may exist.
	uGuard, err := sess.OpenUDP()
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "224.0.0.1"} {
		if err := uGuard.SendTo(bad, 53, []byte("blocked")); err != nil {
			t.Fatalf("SendTo(%s): %v", bad, err)
		}
	}

	// Small fast-path echo + large fragmented echo (3500B > 1140B).
	u, err := sess.OpenUDP()
	if err != nil {
		t.Fatal(err)
	}
	small := []byte("e2e-exit-udp-direct-small")
	if err := u.SendTo("93.184.216.34", 5353, small); err != nil {
		t.Fatalf("SendTo(small): %v", err)
	}
	_, gotSmall, err := u.Receive(ctx)
	if err != nil {
		t.Fatalf("Receive(small): %v", err)
	}
	if !bytes.Equal(gotSmall, small) {
		t.Fatalf("small echo = %q, want %q", gotSmall, small)
	}
	if got := exitSrv.ActiveUDPSessions(); got != 1 {
		t.Fatalf("ActiveUDPSessions() = %d, want 1 (private targets must open 0 NAT sockets)", got)
	}
	_ = uGuard.Close()

	large := bytes.Repeat([]byte("DIRECT-FRAG-UDP-"), 220) // 3520 bytes -> 4 fragments
	if err := u.SendTo("93.184.216.34", 5353, large); err != nil {
		t.Fatalf("SendTo(large): %v", err)
	}
	_, gotLarge, err := u.Receive(ctx)
	if err != nil {
		t.Fatalf("Receive(large): %v", err)
	}
	if !bytes.Equal(gotLarge, large) {
		t.Fatalf("large echo mismatch: len %d vs %d", len(gotLarge), len(large))
	}

	// CtrlCloseUDP must reclaim the remote UDP NAT socket immediately.
	if err := u.Close(); err != nil {
		t.Fatalf("u.Close(): %v", err)
	}
	waitE2EActiveUDPSessions(t, exitSrv, 0)
}

func TestExitInRoomPeerRelayFallback(t *testing.T) {
	t.Parallel()
	m := newDirectMesh(t, server.Config{})

	exitSrv := &exit.Server{}
	target := m.addRoomNode(t, "exit-target")
	relayNode := m.addRoomNode(t, "exit-relay")
	m.startExitRoomNode(t, target, exitSrv)
	m.startRoomNode(t, relayNode)

	// Reserve a non-ephemeral dead UDP port so direct candidates fail while
	// exit-relay is online in the room. Exit dials must succeed over the
	// in-room peer relay (blind Geneve forwarder with end-to-end tunn-exit/1
	// QUIC) without ever touching the central TCP relay.
	deadPort := testport.FreeUDPPort(t)

	callerSigner := loadSSHSigner(t, m.adminKey)
	pool := &relayssh.RelayPool{}
	defer pool.Close()
	rc := relayssh.NewRelayClient(relayssh.RelayClientConfig{
		Relay:  fmt.Sprintf("127.0.0.1:%d", m.holderPort),
		User:   "admin",
		Target: "exit-target.tunn",
		Signer: callerSigner,
		Pool:   pool,
	})
	tr := &forcePeerRelayTransport{inner: rc, deadPort: deadPort}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var dialLog syncBuf
	ec, err := tunndial.DialExitQUIC(ctx, tunndial.Config{
		Target:          "exit-target.tunn",
		StunPrimary:     "off",
		HeadStart:       30 * time.Millisecond,
		WanWindow:       30 * time.Millisecond,
		LANDialTimeout:  5 * time.Second,
		PeerRelayWindow: 5 * time.Second,
		Debug:           true,
		Log:             &dialLog,
		RelayTransport:  tr,
	})
	if err != nil {
		t.Fatalf("DialExitQUIC over in-room peer relay failed: %v\ndial log:\n%s", err, dialLog.String())
	}
	defer ec.Close()
	if ec.PathKind != "peer-relay" {
		t.Errorf("PathKind = %q, want peer-relay", ec.PathKind)
	}
	if ec.RelayName != "exit-relay" {
		t.Errorf("RelayName = %q, want exit-relay", ec.RelayName)
	}
	if got := ec.Conn.ConnectionState().TLS.NegotiatedProtocol; got != link.DirectALPNExit {
		t.Errorf("NegotiatedProtocol = %q, want %q", got, link.DirectALPNExit)
	}
	if !tr.relayCalled.Load() {
		t.Fatal("DialExitQUIC skipped peer-relay signaling, want an Exit=true RelayReq")
	}
	if !tr.exitReq.Load() {
		t.Fatal("DialExitQUIC sent RelayReq without Exit=true")
	}
	if n, ok := m.nodeNamed("exit-target"); ok {
		if n.BytesIn != 0 || n.BytesOut != 0 {
			t.Fatalf("central relay carried bytes: in=%d out=%d", n.BytesIn, n.BytesOut)
		}
	}
}

func TestExitStreamRelayGating(t *testing.T) {
	t.Parallel()
	m := newDirectMesh(t, server.Config{})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()
	echoAddr := ln.Addr().String()

	exitSrv := &exit.Server{
		DialTCP: func(ctx context.Context, _ netip.AddrPort) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", echoAddr)
		},
	}

	defaultNode := m.addRoomNode(t, "exit-on")
	m.startExitRoomNodeWithNoRelay(t, defaultNode, exitSrv, false)

	noRelayNode := m.addRoomNode(t, "exit-off")
	m.startExitRoomNodeWithNoRelay(t, noRelayNode, exitSrv, true)

	callerSigner := loadSSHSigner(t, m.adminKey)
	pool := &relayssh.RelayPool{}
	defer pool.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. info --json reports "relay": true for the default node and omits relay for the NoRelay node.
	rawInfo, err := relayssh.RelayExec(ctx, relayssh.RelayClientConfig{
		Relay:  fmt.Sprintf("127.0.0.1:%d", m.holderPort),
		User:   "admin",
		Signer: callerSigner,
		Pool:   pool,
	}, "info --json")
	if err != nil {
		t.Fatalf("info --json: %v", err)
	}
	var parsed struct {
		Nodes []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
			Relay  *bool  `json:"relay"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(rawInfo, &parsed); err != nil {
		t.Fatalf("unmarshal info --json: %v\n%s", err, rawInfo)
	}
	seenOn, seenOff := false, false
	for _, n := range parsed.Nodes {
		switch n.Name {
		case "exit-on":
			seenOn = true
			if n.Status != "online" || n.Relay == nil || !*n.Relay {
				t.Fatalf("exit-on in info --json = %+v, want status=online relay=true", n)
			}
		case "exit-off":
			seenOff = true
			if n.Status != "online" || (n.Relay != nil && *n.Relay) {
				t.Fatalf("exit-off in info --json = %+v, want status=online relay omitted/false", n)
			}
		}
	}
	if !seenOn || !seenOff {
		t.Fatalf("info --json missing nodes (seenOn=%v seenOff=%v): %s", seenOn, seenOff, rawInfo)
	}

	// 2. NoRelay node refuses DirectALPNExit at the TLS handshake.
	rcOff := relayssh.NewRelayClient(relayssh.RelayClientConfig{
		Relay:  fmt.Sprintf("127.0.0.1:%d", m.holderPort),
		User:   "admin",
		Target: "exit-off.tunn",
		Signer: callerSigner,
		Pool:   pool,
	})
	dialOffCtx, cancelOff := context.WithTimeout(ctx, 5*time.Second)
	defer cancelOff()
	if ecOff, err := tunndial.DialExitQUIC(dialOffCtx, tunndial.Config{
		Target:         "exit-off.tunn",
		StunPrimary:    "off",
		RelayTransport: rcOff,
	}); err == nil {
		_ = ecOff.Close()
		t.Fatal("DialExitQUIC(exit-off / NoRelay=true) succeeded, want TLS/ALPN refusal")
	}

	// 3. Default node (NoRelay=false) passes authenticated TCP echo e2e.
	rcOn := relayssh.NewRelayClient(relayssh.RelayClientConfig{
		Relay:  fmt.Sprintf("127.0.0.1:%d", m.holderPort),
		User:   "admin",
		Target: "exit-on.tunn",
		Signer: callerSigner,
		Pool:   pool,
	})
	ecOn, err := tunndial.DialExitQUIC(ctx, tunndial.Config{
		Target:         "exit-on.tunn",
		StunPrimary:    "off",
		RelayTransport: rcOn,
	})
	if err != nil {
		t.Fatalf("DialExitQUIC(exit-on): %v", err)
	}
	defer ecOn.Close()

	sess, err := exit.DialSession(ctx, ecOn.Conn, nil, func(context.Context) ([]ssh.Signer, func(), error) {
		return []ssh.Signer{callerSigner}, func() {}, nil
	})
	if err != nil {
		t.Fatalf("DialSession(exit-on): %v", err)
	}
	defer sess.Close()

	c, err := sess.DialTCP(ctx, "93.184.216.34", 80)
	if err != nil {
		t.Fatalf("DialTCP(exit-on): %v", err)
	}
	msg := []byte("hello from default StreamRelay exit")
	if _, err := c.Write(msg); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("echo = %q, want %q", got, msg)
	}
	_ = c.Close()
}
