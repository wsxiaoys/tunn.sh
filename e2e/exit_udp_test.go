package e2e

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	tunndial "tunn.sh/internal/dial"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/node"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/server"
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
// unreachable direct candidate (simulating symmetric NAT), forcing DialExitQUIC
// to establish the connection over the real in-room Geneve peer-relay node.
type forcePeerRelayTransport struct {
	inner    tunndial.RelayTransport
	deadPort int
}

type deadPunch struct {
	inner    tunndial.RelayPunch
	deadPort int
}

func (p *deadPunch) Exchange(req proto.PunchReq) (proto.PunchResp, error) {
	req.Candidates = []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: p.deadPort}}
	resp, err := p.inner.Exchange(req)
	if err != nil {
		return resp, err
	}
	resp.Candidates = []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: p.deadPort}}
	return resp, nil
}

func (p *deadPunch) Close() error { return p.inner.Close() }

func (f *forcePeerRelayTransport) StartPunch(ctx context.Context) (tunndial.RelayPunch, error) {
	p, err := f.inner.StartPunch(ctx)
	if err != nil {
		return nil, err
	}
	return &deadPunch{inner: p, deadPort: f.deadPort}, nil
}

func (f *forcePeerRelayTransport) Relay(ctx context.Context, req proto.RelayReq) (proto.RelayResp, error) {
	return f.inner.Relay(ctx, req)
}

func (f *forcePeerRelayTransport) DialRelay(ctx context.Context) (tunndial.Duplex, error) {
	return f.inner.DialRelay(ctx)
}

func TestExitUDPDirect(t *testing.T) {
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
	pool := &tunndial.RelayPool{}
	defer pool.Close()
	rc := tunndial.NewRelayClient(tunndial.RelayClientConfig{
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
	uGuard, err := sess.OpenUDP()
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "224.0.0.1"} {
		if err := uGuard.SendTo(bad, 53, []byte("blocked")); err != nil {
			t.Fatalf("SendTo(%s): %v", bad, err)
		}
	}
	time.Sleep(150 * time.Millisecond)
	if got := exitSrv.ActiveUDPSessions(); got != 0 {
		t.Fatalf("ActiveUDPSessions() after private targets = %d, want 0", got)
	}
	_ = uGuard.Close()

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
	if exitSrv.ActiveUDPSessions() != 1 {
		t.Fatalf("ActiveUDPSessions() = %d, want 1", exitSrv.ActiveUDPSessions())
	}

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

func TestExitUDPPeerRelay(t *testing.T) {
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

	target := m.addRoomNode(t, "exit-target")
	relayNode := m.addRoomNode(t, "exit-relay")
	m.startExitRoomNode(t, target, exitSrv)
	m.startRoomNode(t, relayNode)

	// Bind and close a dead UDP port so direct candidates fail and peer-relay wins.
	deadPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	deadPort := deadPC.LocalAddr().(*net.UDPAddr).Port
	_ = deadPC.Close()

	callerSigner := loadSSHSigner(t, m.adminKey)
	pool := &tunndial.RelayPool{}
	defer pool.Close()
	rc := tunndial.NewRelayClient(tunndial.RelayClientConfig{
		Relay:  fmt.Sprintf("127.0.0.1:%d", m.holderPort),
		User:   "admin",
		Target: "exit-target.tunn",
		Signer: callerSigner,
		Pool:   pool,
	})
	tr := &forcePeerRelayTransport{inner: rc, deadPort: deadPort}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	ec, err := tunndial.DialExitQUIC(ctx, tunndial.Config{
		Target:          "exit-target.tunn",
		StunPrimary:     "off",
		HeadStart:       30 * time.Millisecond,
		WanWindow:       30 * time.Millisecond,
		PeerRelayWindow: 5 * time.Second,
		RelayTransport:  tr,
	})
	if err != nil {
		t.Fatalf("DialExitQUIC(peer-relay): %v", err)
	}
	defer ec.Close()
	if ec.PathKind != "peer-relay" {
		t.Fatalf("PathKind = %q, want peer-relay", ec.PathKind)
	}

	sess, err := exit.DialSession(ctx, ec.Conn, nil, func(context.Context) ([]ssh.Signer, func(), error) {
		return []ssh.Signer{callerSigner}, func() {}, nil
	})
	if err != nil {
		t.Fatalf("DialSession: %v", err)
	}
	defer sess.Close()
	sess.SetPathKind(ec.PathKind)
	if sess.MaxDatagramSize() != exit.DefaultUDPMaxDatagramPeerRelay {
		t.Fatalf("MaxDatagramSize() = %d, want %d", sess.MaxDatagramSize(), exit.DefaultUDPMaxDatagramPeerRelay)
	}

	// Large payload forcing fragmentation over Geneve peer-relay (1080B max).
	u, err := sess.OpenUDP()
	if err != nil {
		t.Fatal(err)
	}
	large := bytes.Repeat([]byte("PEER-RELAY-FRAG-"), 220) // 3520 bytes -> 4 fragments
	if err := u.SendTo("93.184.216.34", 5353, large); err != nil {
		t.Fatalf("SendTo(peer-relay large): %v", err)
	}
	_, gotLarge, err := u.Receive(ctx)
	if err != nil {
		t.Fatalf("Receive(peer-relay large): %v", err)
	}
	if !bytes.Equal(gotLarge, large) {
		t.Fatalf("peer-relay large echo mismatch: len %d vs %d", len(gotLarge), len(large))
	}
	if exitSrv.ActiveUDPSessions() != 1 {
		t.Fatalf("ActiveUDPSessions() = %d, want 1", exitSrv.ActiveUDPSessions())
	}

	// Private target dropped silently (no second NAT socket opened).
	uGuard, err := sess.OpenUDP()
	if err != nil {
		t.Fatal(err)
	}
	_ = uGuard.SendTo("127.0.0.1", 53, []byte("blocked"))
	time.Sleep(150 * time.Millisecond)
	if exitSrv.ActiveUDPSessions() != 1 {
		t.Fatalf("ActiveUDPSessions() after blocked target = %d, want 1", exitSrv.ActiveUDPSessions())
	}
	_ = uGuard.Close()

	// CtrlCloseUDP reclaims remote NAT socket.
	if err := u.Close(); err != nil {
		t.Fatalf("u.Close(): %v", err)
	}
	waitE2EActiveUDPSessions(t, exitSrv, 0)

	// Confirm central relay carried 0 session bytes.
	if n, ok := m.nodeNamed("exit-target"); ok {
		if n.BytesIn != 0 || n.BytesOut != 0 {
			t.Fatalf("central relay carried bytes: in=%d out=%d", n.BytesIn, n.BytesOut)
		}
	}
}
