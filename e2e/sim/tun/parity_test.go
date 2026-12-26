//go:build !windows

package tunsim

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/socks"
	"tunn.sh/internal/tun"
	"tunn.sh/internal/x/testing/natlab"
)

// rejectNodeDialer is a socks.Dialer that always rejects room-node dials so
// parity tests can verify unknown/invalid .tunn hosts never leak to Exit.
type rejectNodeDialer struct{}

func (rejectNodeDialer) Dial(_ context.Context, node string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
	return nil, nil, fmt.Errorf("test: room node %q unavailable", node)
}

// socks5DialNoAuth performs a no-auth SOCKS5 CONNECT handshake to proxyAddr for
// host:port and returns the connected socket and SOCKS5 reply code.
func socks5DialNoAuth(ctx context.Context, proxyAddr, host string, port uint16) (net.Conn, byte, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, 0, err
	}
	dl := time.Now().Add(5 * time.Second)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = conn.SetDeadline(dl)

	// Method negotiation: VER=5, NMETHODS=1, NOAUTH=0.
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		_ = conn.Close()
		return nil, 0, err
	}
	var mresp [2]byte
	if _, err := io.ReadFull(conn, mresp[:]); err != nil {
		_ = conn.Close()
		return nil, 0, err
	}
	if mresp[0] != 0x05 || mresp[1] != 0x00 {
		_ = conn.Close()
		return nil, 0, fmt.Errorf("socks5 method rejected: %x", mresp)
	}

	// Build CONNECT request.
	req := []byte{0x05, 0x01, 0x00}
	if ip, err := netip.ParseAddr(host); err == nil {
		u := ip.Unmap()
		if u.Is4() {
			a4 := u.As4()
			req = append(req, 0x01)
			req = append(req, a4[:]...)
		} else {
			a16 := u.As16()
			req = append(req, 0x04)
			req = append(req, a16[:]...)
		}
	} else {
		if len(host) > 255 {
			_ = conn.Close()
			return nil, 0, fmt.Errorf("domain too long: %q", host)
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}
	req = binary.BigEndian.AppendUint16(req, port)
	if _, err := conn.Write(req); err != nil {
		_ = conn.Close()
		return nil, 0, err
	}

	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		_ = conn.Close()
		return nil, 0, err
	}
	var addrLen int
	switch hdr[3] {
	case 0x01:
		addrLen = 4
	case 0x04:
		addrLen = 16
	case 0x03:
		var l [1]byte
		if _, err := io.ReadFull(conn, l[:]); err != nil {
			_ = conn.Close()
			return nil, 0, err
		}
		addrLen = int(l[0])
	default:
		_ = conn.Close()
		return nil, hdr[1], fmt.Errorf("unexpected atyp %d", hdr[3])
	}
	discard := make([]byte, addrLen+2)
	if _, err := io.ReadFull(conn, discard); err != nil {
		_ = conn.Close()
		return nil, hdr[1], err
	}
	if hdr[1] != 0x00 {
		_ = conn.Close()
		return nil, hdr[1], nil
	}
	return conn, 0x00, nil
}

func socks5Echo(ctx context.Context, proxyAddr, host string, port uint16, msg string) (string, byte, error) {
	conn, rep, err := socks5DialNoAuth(ctx, proxyAddr, host, port)
	if err != nil || rep != 0x00 {
		return "", rep, err
	}
	defer conn.Close()
	if _, err := conn.Write([]byte(msg)); err != nil {
		return "", 0, err
	}
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	got, err := io.ReadAll(conn)
	if err != nil {
		return "", 0, err
	}
	return string(got), 0x00, nil
}

func httpConnectEcho(ctx context.Context, proxyAddr, target, msg string) (string, int, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return "", 0, err
	}
	defer conn.Close()
	dl := time.Now().Add(5 * time.Second)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = conn.SetDeadline(dl)

	req := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	if _, err := conn.Write([]byte(req)); err != nil {
		return "", 0, err
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		return "", 0, err
	}
	var code int
	_, _ = fmt.Sscanf(statusLine, "HTTP/1.1 %d", &code)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return "", code, err
		}
		if line == "\r\n" {
			break
		}
	}
	if code != 200 {
		return "", code, nil
	}
	if _, err := conn.Write([]byte(msg)); err != nil {
		return "", code, err
	}
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	got, err := io.ReadAll(br)
	if err != nil {
		return "", code, err
	}
	return string(got), code, nil
}

// TestTunSimThreeEntrypointParity verifies routing and bypass parity across
// all 3 local traffic entrypoints wired against the same natlab Exit nodes
// (exit-a, exit-b), AMP-1 relay, and direct echo backends:
//  1. tun.Engine
//  2. socks.Server
//  3. exit.MixedServer
//
// Documented contract differences between entrypoints are explicitly asserted:
//   - On Clear() (no exit selected), tun.Engine and socks.Server fall back
//     ActionExit traffic to direct, whereas exit.MixedServer fails closed with
//     ErrNoExitNode (per internal/exit/mixed_test.go) while still routing
//     ActionDirect / private targets directly.
//   - exit.MixedServer uses ModeAll + DirectHosts (no SetRoutePolicy API),
//     whereas tun.Engine and socks.Server support dynamic exitroute policies
//     (e.g. bypass:86 / only:86).
func TestTunSimThreeEntrypointParity(t *testing.T) {
	t.Parallel()

	sim := newTunSim(t, defaultTunSimOptions(601))
	sim.amp2.enabled.Store(false) // deterministic AMP-1

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	// Wire exit.MixedServer against the SAME sim.client and direct echo backend.
	var mixedDirectHits atomic.Int64
	mixedSrv, err := exit.NewMixedServer(exit.MixedConfig{
		Addr:        "127.0.0.1:0",
		Client:      sim.client,
		DirectHosts: []string{directTestHost, publicCNIP.String()},
		ResolveDirect: func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		},
		DirectDial: func(dctx context.Context, network, _ string) (net.Conn, error) {
			mixedDirectHits.Add(1)
			var d net.Dialer
			return d.DialContext(dctx, network, sim.directTCPV4Addr)
		},
		Log: &sim.logBuf,
	})
	if err != nil {
		t.Fatalf("NewMixedServer: %v", err)
	}
	mixedLn, err := mixedSrv.Listen()
	if err != nil {
		t.Fatalf("mixedSrv.Listen: %v", err)
	}
	mixedDone := make(chan error, 1)
	go func() { mixedDone <- mixedSrv.Serve(mixedLn) }()
	t.Cleanup(func() {
		_ = mixedSrv.Close()
		<-mixedDone
	})
	mixedAddr := mixedLn.Addr().String()

	// Forward OnBypassIP from sim.dialer to mixedSrv as well as tun.Engine.
	sim.mu.Lock()
	sim.extraBypassCB = mixedSrv.AddBypassIP
	sim.mu.Unlock()

	// Wire socks.Server against the SAME natlab Exit nodes and exitdial.Dialer.
	socksSrv, err := socks.Start(socks.Config{
		NoAuth: true,
		Nodes: []socks.NodeEntry{
			{Name: "exit-a", HostKey: sim.exitA.hostKeyLine},
			{Name: "exit-b", HostKey: sim.exitB.hostKeyLine},
		},
		Dialer:             rejectNodeDialer{},
		ExitDial:           sim.dialer.DialExit,
		ExitPeerRelayDial:  sim.dialer.DialExitPeerRelay,
		ExitDirectDial:     sim.dialer.DialExitDirect,
		ExitDegradedRelays: sim.dialer.DegradedRelays(),
		Log:                &sim.logBuf,
	})
	if err != nil {
		t.Fatalf("socks.Start: %v", err)
	}
	t.Cleanup(func() { _ = socksSrv.Close() })
	socksAddr := socksSrv.Addr()

	// Select exit-a on both shared sim.client (tun + mixed) and socksSrv.
	sim.withAMPsDisabled(func() {
		if st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.hostKeyLine}); err != nil || st != exit.StatusDirectWAN {
			t.Fatalf("sim.client.Select(exit-a): status=%q err=%v", st, err)
		}
		if st, err := socksSrv.SetExit(ctx, "exit-a"); err != nil || st != exit.StatusDirectWAN {
			t.Fatalf("socksSrv.SetExit(exit-a): status=%q err=%v", st, err)
		}
	})

	directV4Port := netip.MustParseAddrPort(sim.directTCPV4Addr).Port()
	directV6Port := netip.MustParseAddrPort(sim.directTCPV6Addr).Port()
	exitAIP := sim.exitA.ep.PublicAddr().Addr()
	amp1IP := sim.amp1.ep.PublicAddr().Addr()

	totalExitHits := func() int64 {
		return sim.exitA.tcpHits.Load() + sim.exitA.udpHits.Load() +
			sim.exitB.tcpHits.Load() + sim.exitB.udpHits.Load()
	}

	// --- Case 1: Public domain matching ActionExit -> routed via Exit (exit-a) ---
	t.Run("ActionExit_PublicDomain", func(t *testing.T) {
		// tun.Engine
		fakeIP, err := sim.clientStack.queryDNSA(ctx, publicEchoHost)
		if err != nil || !tun.DefaultFakeIPPrefix.Contains(fakeIP) {
			t.Fatalf("tun DNS(%s) = %v, err=%v", publicEchoHost, fakeIP, err)
		}
		if got, err := sim.tunEchoTCP(ctx, fakeIP, echoPort, "p1-tun"); err != nil || got != "exit-a:p1-tun" {
			t.Fatalf("tun TCP = %q, err=%v", got, err)
		}
		// socks.Server
		if got, rep, err := socks5Echo(ctx, socksAddr, publicEchoHost, echoPort, "p1-socks"); err != nil || rep != 0 || got != "exit-a:p1-socks" {
			t.Fatalf("socks TCP = %q rep=%#x err=%v", got, rep, err)
		}
		// exit.MixedServer (SOCKS5 + HTTP CONNECT)
		if got, rep, err := socks5Echo(ctx, mixedAddr, publicEchoHost, echoPort, "p1-mixed-s5"); err != nil || rep != 0 || got != "exit-a:p1-mixed-s5" {
			t.Fatalf("mixed SOCKS5 = %q rep=%#x err=%v", got, rep, err)
		}
		if got, code, err := httpConnectEcho(ctx, mixedAddr, fmt.Sprintf("%s:%d", publicEchoHost, echoPort), "p1-mixed-http"); err != nil || code != 200 || got != "exit-a:p1-mixed-http" {
			t.Fatalf("mixed HTTP CONNECT = %q code=%d err=%v", got, code, err)
		}
	})

	// --- Case 2: Private / LAN IP -> routed direct ---
	t.Run("PrivateIP_Direct", func(t *testing.T) {
		beforeExit := totalExitHits()

		if got, err := sim.tunEchoTCP(ctx, netip.MustParseAddr("127.0.0.1"), directV4Port, "p3-tun"); err != nil || got != "direct:p3-tun" {
			t.Fatalf("tun private IP = %q, err=%v", got, err)
		}
		if got, rep, err := socks5Echo(ctx, socksAddr, "127.0.0.1", directV4Port, "p3-socks"); err != nil || rep != 0 || got != "direct:p3-socks" {
			t.Fatalf("socks private IP = %q rep=%#x err=%v", got, rep, err)
		}
		if got, rep, err := socks5Echo(ctx, mixedAddr, "127.0.0.1", directV4Port, "p3-mixed"); err != nil || rep != 0 || got != "direct:p3-mixed" {
			t.Fatalf("mixed private IP = %q rep=%#x err=%v", got, rep, err)
		}
		if got := totalExitHits(); got != beforeExit {
			t.Fatalf("private IP traffic leaked to Exit: hits=%d want %d", got, beforeExit)
		}
	})

	// --- Case 3: Public domain / CIDR matching ActionDirect -> routed direct (NOT via Exit) ---
	t.Run("ActionDirect_PublicDomainAndCIDR", func(t *testing.T) {
		beforeExit := totalExitHits()

		// tun.Engine: DirectHosts domain (direct.example) + bypass:86 domain (baidu.com).
		directIP, err := sim.clientStack.queryDNSA(ctx, directTestHost)
		if err != nil || tun.DefaultFakeIPPrefix.Contains(directIP) {
			t.Fatalf("tun DirectHosts DNS(%s) = %v, err=%v", directTestHost, directIP, err)
		}
		if got, err := sim.tunEchoTCP(ctx, directIP, directV4Port, "p2-tun-dh"); err != nil || got != "direct:p2-tun-dh" {
			t.Fatalf("tun DirectHosts TCP = %q, err=%v", got, err)
		}
		sim.eng.SetRoutePolicy(exitroute.Policy{Mode: exitroute.ModeBypass, Code: 86})
		defer sim.eng.SetRoutePolicy(exitroute.Policy{Mode: exitroute.ModeAll})
		cnIP, err := sim.clientStack.queryDNSA(ctx, cnBypassHost)
		if err != nil || tun.DefaultFakeIPPrefix.Contains(cnIP) {
			t.Fatalf("tun bypass:86 DNS(%s) = %v, err=%v", cnBypassHost, cnIP, err)
		}
		if got, err := sim.tunEchoTCP(ctx, cnIP, directV4Port, "p2-tun-cn"); err != nil || got != "direct:p2-tun-cn" {
			t.Fatalf("tun bypass:86 TCP = %q, err=%v", got, err)
		}

		// exit.MixedServer: DirectHosts domain + literal CIDR/IP.
		if got, rep, err := socks5Echo(ctx, mixedAddr, directTestHost, echoPort, "p2-mixed-dh"); err != nil || rep != 0 || got != "direct:p2-mixed-dh" {
			t.Fatalf("mixed DirectHosts domain = %q rep=%#x err=%v", got, rep, err)
		}
		if got, rep, err := socks5Echo(ctx, mixedAddr, publicCNIP.String(), echoPort, "p2-mixed-ip"); err != nil || rep != 0 || got != "direct:p2-mixed-ip" {
			t.Fatalf("mixed DirectHosts IP = %q rep=%#x err=%v", got, rep, err)
		}

		// socks.Server: under only:86, a non-region domain is ActionDirect
		// (must NOT hit Exit), while baidu.com IS ActionExit (routes via exit-a).
		if _, err := socksSrv.SetExitRoute("only:86"); err != nil {
			t.Fatalf("socksSrv.SetExitRoute(only:86): %v", err)
		}
		defer func() { _, _ = socksSrv.SetExitRoute("") }()
		sctx, scancel := context.WithTimeout(ctx, 300*time.Millisecond)
		_, _, _ = socks5Echo(sctx, socksAddr, "direct-only86.invalid", echoPort, "p2-socks-direct")
		scancel()
		if got := totalExitHits(); got != beforeExit {
			t.Fatalf("ActionDirect traffic leaked to Exit: hits=%d want %d", got, beforeExit)
		}
		// Verify baidu.com DOES route via Exit under only:86.
		if got, rep, err := socks5Echo(ctx, socksAddr, cnBypassHost, echoPort, "p2-socks-only86-exit"); err != nil || rep != 0 || got != "exit-a:p2-socks-only86-exit" {
			t.Fatalf("socks only:86 ActionExit(baidu.com) = %q rep=%#x err=%v", got, rep, err)
		}
	})

	// --- Case 4: Exit node's own public IP (exit-self-IP) -> bypassed direct (no loop!) ---
	t.Run("ExitSelfIP_BypassDirect", func(t *testing.T) {
		beforeExit := totalExitHits()

		// tun.Engine: IsBypassIP holds dynamically; dialing exitAIP through TUN must NOT hit exit-a.
		if !sim.eng.IsBypassIP(exitAIP) {
			t.Fatalf("tun eng.IsBypassIP(exitA=%v) = false, want true", exitAIP)
		}
		dctx, dcancel := context.WithTimeout(ctx, 250*time.Millisecond)
		_, _ = sim.tunEchoTCP(dctx, exitAIP, echoPort, "p4-tun-self")
		dcancel()

		// exit.MixedServer: IsBypassIP holds dynamically; routes via DirectDial -> "direct:...".
		if !mixedSrv.IsBypassIP(exitAIP) {
			t.Fatalf("mixed IsBypassIP(exitA=%v) = false, want true", exitAIP)
		}
		if got, rep, err := socks5Echo(ctx, mixedAddr, exitAIP.String(), echoPort, "p4-mixed-self"); err != nil || rep != 0 || got != "direct:p4-mixed-self" {
			t.Fatalf("mixed exit-self-IP = %q rep=%#x err=%v", got, rep, err)
		}

		// socks.Server: isActiveExitIP bypasses exit-a (0 exit hits).
		// Use a short client read deadline since 198.51.100.x is unroutable on the host.
		sctx, scancel := context.WithTimeout(ctx, 250*time.Millisecond)
		_, _, _ = socks5Echo(sctx, socksAddr, exitAIP.String(), echoPort, "p4-socks-self")
		scancel()

		if got := totalExitHits(); got != beforeExit {
			t.Fatalf("exit-self-IP traffic looped into Exit: hits=%d want %d", got, beforeExit)
		}
		sim.osRouter.AssertNoLoops(t, "parity-exit-self-ip")
	})

	// --- Case 5: Active AMP/relay IP -> bypassed direct ---
	t.Run("ActiveAMPIP_BypassDirect", func(t *testing.T) {
		// Force direct down so both sim.client and socksSrv switch to AMP-1.
		sim.SetDirectImpairment(sim.exitA, natlab.Impairment{LossRate: 1.0})
		sim.client.Reset()
		if st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.hostKeyLine}); err != nil || st != exit.StatusPeerRelay {
			t.Fatalf("sim.client.Select(exit-a via AMP-1): status=%q err=%v", st, err)
		}
		if sim.client.RemoteIP() != amp1IP {
			t.Fatalf("sim.client.RemoteIP() = %v, want AMP-1 %v", sim.client.RemoteIP(), amp1IP)
		}
		socksSrv.ResetExit()
		if st, err := socksSrv.SetExit(ctx, "exit-a"); err != nil || st != exit.StatusPeerRelay {
			t.Fatalf("socksSrv.SetExit(exit-a via AMP-1): status=%q err=%v", st, err)
		}

		beforeExit := totalExitHits()

		// tun.Engine
		if !sim.eng.IsBypassIP(amp1IP) {
			t.Fatalf("tun eng.IsBypassIP(amp1=%v) = false, want true", amp1IP)
		}
		dctx, dcancel := context.WithTimeout(ctx, 250*time.Millisecond)
		_, _ = sim.tunEchoTCP(dctx, amp1IP, echoPort, "p5-tun-amp")
		dcancel()

		// exit.MixedServer
		if !mixedSrv.IsBypassIP(amp1IP) {
			t.Fatalf("mixed IsBypassIP(amp1=%v) = false, want true", amp1IP)
		}
		if got, rep, err := socks5Echo(ctx, mixedAddr, amp1IP.String(), echoPort, "p5-mixed-amp"); err != nil || rep != 0 || got != "direct:p5-mixed-amp" {
			t.Fatalf("mixed AMP IP = %q rep=%#x err=%v", got, rep, err)
		}

		// socks.Server (RemoteIP == amp1IP -> isActiveExitIP bypasses exit).
		sctx, scancel := context.WithTimeout(ctx, 250*time.Millisecond)
		_, _, _ = socks5Echo(sctx, socksAddr, amp1IP.String(), echoPort, "p5-socks-amp")
		scancel()

		if got := totalExitHits(); got != beforeExit {
			t.Fatalf("active AMP IP traffic looped into Exit: hits=%d want %d", got, beforeExit)
		}
		sim.osRouter.AssertNoLoops(t, "parity-amp-ip")

		// Restore direct link for remaining cases.
		sim.SetDirectImpairment(sim.exitA, natlab.Impairment{Latency: 10 * time.Millisecond})
		sim.client.Reset()
		sim.dialer.ClearDegraded()
		sim.withAMPsDisabled(func() {
			if st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.hostKeyLine}); err != nil || st != exit.StatusDirectWAN {
				t.Fatalf("restore sim.client(exit-a direct): status=%q err=%v", st, err)
			}
			socksSrv.ResetExit()
			if st, err := socksSrv.SetExit(ctx, "exit-a"); err != nil || st != exit.StatusDirectWAN {
				t.Fatalf("restore socksSrv(exit-a direct): status=%q err=%v", st, err)
			}
		})
	})

	// --- Case 6: Invalid / unknown .tunn host -> rejected cleanly (never leaked to Exit or public DNS) ---
	t.Run("InvalidAndUnknownTunn_Rejected", func(t *testing.T) {
		beforeExit := totalExitHits()
		beforeMixedDirect := mixedDirectHits.Load()

		// tun.Engine: unknown.tunn and a.b.tunn get Fake-IP (never hit upstream DNS) and RST on TCP / drop on UDP.
		for _, host := range []string{"unknown.tunn", "a.b.tunn"} {
			fakeIP, err := sim.clientStack.queryDNSA(ctx, host)
			if err != nil || !tun.DefaultFakeIPPrefix.Contains(fakeIP) {
				t.Fatalf("tun DNS(%s) = %v, err=%v; want Fake-IP (no public DNS leak)", host, fakeIP, err)
			}
			dctx, dcancel := context.WithTimeout(ctx, 2*time.Second)
			_, tcpErr := sim.tunEchoTCP(dctx, fakeIP, echoPort, "tunn-reject")
			dcancel()
			if tcpErr == nil {
				t.Fatalf("tun TCP(%s) succeeded, want rejection", host)
			}
		}
		if q, leaked := sim.upstreamDNS.HasTunnQuery(); leaked {
			t.Fatalf("tun leaked .tunn query %q to upstream public DNS", q)
		}

		// socks.Server & exit.MixedServer: unknown.tunn, a.b.tunn, .tunn all rejected cleanly.
		for _, host := range []string{"unknown.tunn", "a.b.tunn", ".tunn"} {
			if _, rep, err := socks5Echo(ctx, socksAddr, host, echoPort, "tunn-socks"); err == nil && rep == 0 {
				t.Fatalf("socks(%s) succeeded, want rejection", host)
			}
			if _, rep, err := socks5Echo(ctx, mixedAddr, host, echoPort, "tunn-mixed"); err == nil && rep == 0 {
				t.Fatalf("mixed(%s) succeeded, want rejection", host)
			} else if err == nil && rep != 0x02 {
				t.Fatalf("mixed(%s) rep = %#x, want 0x02 (ConnectionNotAllowed)", host, rep)
			}
		}

		if got := totalExitHits(); got != beforeExit {
			t.Fatalf("invalid/unknown .tunn leaked to Exit: hits=%d want %d", got, beforeExit)
		}
		if got := mixedDirectHits.Load(); got != beforeMixedDirect {
			t.Fatalf("invalid/unknown .tunn leaked to MixedServer DirectDial: hits=%d want %d", got, beforeMixedDirect)
		}
	})

	// --- Case 7: No exit selected (Clear) -> consistent per-entrypoint contract ---
	t.Run("ClearExit_Contract", func(t *testing.T) {
		sim.client.Clear()
		if _, err := socksSrv.SetExit(ctx, ""); err != nil {
			t.Fatalf("socksSrv.SetExit(clear): %v", err)
		}
		beforeExit := totalExitHits()

		// tun.Engine: ActionExit falls back to ActionDirect (no Fake-IP, resolves ::1 directly).
		fbIP, err := sim.clientStack.queryDNSAAAA(ctx, "clear-fallback.example")
		if err != nil || fbIP != netip.MustParseAddr("::1") {
			t.Fatalf("tun DNS after Clear() = %v, err=%v; want ::1", fbIP, err)
		}
		if got, err := sim.tunEchoTCP(ctx, fbIP, directV6Port, "p7-tun-clear"); err != nil || got != "direct:p7-tun-clear" {
			t.Fatalf("tun fallback TCP = %q, err=%v", got, err)
		}

		// socks.Server: falls back to direct (0 exit hits; private IP still works direct).
		if got, rep, err := socks5Echo(ctx, socksAddr, "127.0.0.1", directV4Port, "p7-socks-direct"); err != nil || rep != 0 || got != "direct:p7-socks-direct" {
			t.Fatalf("socks direct after Clear = %q rep=%#x err=%v", got, rep, err)
		}
		sctx, scancel := context.WithTimeout(ctx, 300*time.Millisecond)
		_, _, _ = socks5Echo(sctx, socksAddr, "clear-check.invalid", echoPort, "p7-socks-clear")
		scancel()

		// exit.MixedServer: documented fail-closed contract on ActionExit (ErrNoExitNode -> SOCKS5 failure / HTTP 502),
		// while private/direct targets still route direct.
		beforeMixedDirect := mixedDirectHits.Load()
		if _, rep, err := socks5Echo(ctx, mixedAddr, publicEchoHost, echoPort, "p7-mixed-clear"); err == nil && rep == 0 {
			t.Fatal("mixed ActionExit after Clear() succeeded, want fail-closed rejection")
		}
		if _, code, err := httpConnectEcho(ctx, mixedAddr, fmt.Sprintf("%s:%d", publicEchoHost, echoPort), "p7-mixed-http-clear"); err == nil && code == 200 {
			t.Fatal("mixed HTTP CONNECT after Clear() returned 200, want 502")
		}
		if mixedDirectHits.Load() != beforeMixedDirect {
			t.Fatal("mixed ActionExit after Clear() unexpectedly dialed direct instead of failing closed")
		}
		if got, rep, err := socks5Echo(ctx, mixedAddr, "127.0.0.1", directV4Port, "p7-mixed-priv"); err != nil || rep != 0 || got != "direct:p7-mixed-priv" {
			t.Fatalf("mixed private IP after Clear = %q rep=%#x err=%v", got, rep, err)
		}

		if got := totalExitHits(); got != beforeExit {
			t.Fatalf("traffic leaked to Exit while cleared: hits=%d want %d", got, beforeExit)
		}
	})

	// --- Case 8: Live exit node hot-swap (exit-a -> exit-b) while listeners stay open ---
	t.Run("LiveHotSwap_ExitA_To_ExitB", func(t *testing.T) {
		// Re-select exit-a first.
		sim.withAMPsDisabled(func() {
			if st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.hostKeyLine}); err != nil || st != exit.StatusDirectWAN {
				t.Fatalf("select exit-a: status=%q err=%v", st, err)
			}
			if st, err := socksSrv.SetExit(ctx, "exit-a"); err != nil || st != exit.StatusDirectWAN {
				t.Fatalf("socks select exit-a: status=%q err=%v", st, err)
			}
		})
		fakeIP, err := sim.clientStack.queryDNSA(ctx, publicEchoHost)
		if err != nil {
			t.Fatalf("tun DNS: %v", err)
		}
		if got, err := sim.tunEchoTCP(ctx, fakeIP, echoPort, "p8-a"); err != nil || got != "exit-a:p8-a" {
			t.Fatalf("tun before swap = %q, err=%v", got, err)
		}
		if got, rep, err := socks5Echo(ctx, socksAddr, publicEchoHost, echoPort, "p8-a"); err != nil || rep != 0 || got != "exit-a:p8-a" {
			t.Fatalf("socks before swap = %q rep=%#x err=%v", got, rep, err)
		}
		if got, rep, err := socks5Echo(ctx, mixedAddr, publicEchoHost, echoPort, "p8-a"); err != nil || rep != 0 || got != "exit-a:p8-a" {
			t.Fatalf("mixed before swap = %q rep=%#x err=%v", got, rep, err)
		}

		// Live hot-swap to exit-b while all 3 listeners / TUN device stay open.
		sim.withAMPsDisabled(func() {
			if st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-b", HostKey: sim.exitB.hostKeyLine}); err != nil || st != exit.StatusDirectWAN {
				t.Fatalf("hot-swap exit-b: status=%q err=%v", st, err)
			}
			if st, err := socksSrv.SetExit(ctx, "exit-b"); err != nil || st != exit.StatusDirectWAN {
				t.Fatalf("socks hot-swap exit-b: status=%q err=%v", st, err)
			}
		})

		// Verify all 3 entrypoints seamlessly route to exit-b (including TUN UDP!).
		if got, err := sim.tunEchoTCP(ctx, fakeIP, echoPort, "p8-b-tcp"); err != nil || got != "exit-b:p8-b-tcp" {
			t.Fatalf("tun TCP after swap = %q, err=%v", got, err)
		}
		if got, err := sim.tunEchoUDP(ctx, fakeIP, echoPort, "p8-b-udp"); err != nil || got != "exit-b:p8-b-udp" {
			t.Fatalf("tun UDP after swap = %q, err=%v", got, err)
		}
		if got, rep, err := socks5Echo(ctx, socksAddr, publicEchoHost, echoPort, "p8-b-socks"); err != nil || rep != 0 || got != "exit-b:p8-b-socks" {
			t.Fatalf("socks after swap = %q rep=%#x err=%v", got, rep, err)
		}
		if got, rep, err := socks5Echo(ctx, mixedAddr, publicEchoHost, echoPort, "p8-b-mixed"); err != nil || rep != 0 || got != "exit-b:p8-b-mixed" {
			t.Fatalf("mixed SOCKS5 after swap = %q rep=%#x err=%v", got, rep, err)
		}
		if got, code, err := httpConnectEcho(ctx, mixedAddr, fmt.Sprintf("%s:%d", publicEchoHost, echoPort), "p8-b-http"); err != nil || code != 200 || got != "exit-b:p8-b-http" {
			t.Fatalf("mixed HTTP CONNECT after swap = %q code=%d err=%v", got, code, err)
		}
	})

	sim.osRouter.AssertNoLoops(t, "parity-final")
}

// TestTunSimRepro_RealIPCacheHijacksPrivateIP is a deterministic reproducer for
// a real production bug in internal/tun:
//
// When an ActionDirect DNS response (e.g., under bypass:86, DirectHosts, or
// while exit is cleared) returns a private/LAN/loopback IP (such as 127.0.0.1
// or 192.168.x.x from a local split-horizon resolver, Pi-hole/ad-blocker, or
// corporate DNS), dnsHandler.recordDirectAnswers caches (ip -> domain) in
// Engine.realIPs without filtering via netiface.IsAllowedExitIP(ip).
//
// After switching policy to ModeAll (or selecting an exit node), any subsequent
// TCP or UDP connection directly to that private/LAN/loopback IP resolves via
// Engine.resolveTarget(dstIP) to the cached public domain name, which matches
// ActionExit and hijacks private/loopback traffic into the Exit node!
func TestTunSimRepro_RealIPCacheHijacksPrivateIP(t *testing.T) {
	t.Parallel()

	sim := newTunSim(t, defaultTunSimOptions(602))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	sim.withAMPsDisabled(func() {
		if st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.hostKeyLine}); err != nil || st != exit.StatusDirectWAN {
			t.Fatalf("Select(exit-a): status=%q err=%v", st, err)
		}
	})

	// 1. Under bypass:86, resolve baidu.com directly; mock upstream DNS returns
	//    127.0.0.1 (modelling a local/ad-blocker/split-horizon DNS returning a
	//    loopback/private IP), which poisons Engine.realIPs[127.0.0.1] = "baidu.com".
	sim.eng.SetRoutePolicy(exitroute.Policy{Mode: exitroute.ModeBypass, Code: 86})
	resolved, err := sim.clientStack.queryDNSA(ctx, cnBypassHost)
	if err != nil {
		t.Fatalf("queryDNSA(%s): %v", cnBypassHost, err)
	}
	if resolved != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("resolved = %v, want 127.0.0.1", resolved)
	}

	// 2. Switch policy back to ModeAll.
	sim.eng.SetRoutePolicy(exitroute.Policy{Mode: exitroute.ModeAll})

	// 3. Dialing 127.0.0.1:<directV4Port> directly MUST stay ActionDirect and
	//    hit the local direct echo server, NEVER exit-a.
	directV4Port := netip.MustParseAddrPort(sim.directTCPV4Addr).Port()
	got, err := sim.tunEchoTCP(ctx, netip.MustParseAddr("127.0.0.1"), directV4Port, "private-ip")
	if err != nil {
		t.Fatalf("tunEchoTCP(127.0.0.1): %v", err)
	}
	if got != "direct:private-ip" {
		t.Fatalf("BUG REPRODUCED: 127.0.0.1:%d was hijacked to %q instead of \"direct:private-ip\" (realIPCache poisoned private IP with %q)",
			directV4Port, got, cnBypassHost)
	}
}

// Compile check for errors/strings usage.
var (
	_ = errors.Is
	_ = strings.TrimSpace
)
