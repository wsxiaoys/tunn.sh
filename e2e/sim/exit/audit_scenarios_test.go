package exitsim

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/e2e/sim/simutil"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/testing/natlab"
)

// TestExitSimAMPMidSessionHardBlackhole probes Scenario A:
// AMP-1 stops forwarding 100% of packets mid-session (hard crash / blackhole)
// while TCP/UDP traffic is active. Direct is unavailable; AMP-2 is healthy at
// the same baseline latency as AMP-1.
func TestExitSimAMPMidSessionHardBlackhole(t *testing.T) {
	t.Parallel()
	opts := defaultSimOptions(501)
	opts.probeDelay = 200 * time.Millisecond
	opts.minDwell = 200 * time.Millisecond
	opts.healthInterval = 80 * time.Millisecond
	opts.probeBackoff = []time.Duration{200 * time.Millisecond, 400 * time.Millisecond}
	sim := newExitSim(t, opts)

	// Force initial session onto AMP-1 (direct unavailable, AMP-2 disabled initially).
	sim.SetDirectImpairment(sim.exitA, natlab.Impairment{LossRate: 1.0})
	sim.amp2.Enabled.Store(false)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a"})
	if err != nil {
		t.Fatalf("Select(exit-a via AMP-1): %v", err)
	}
	if st != exit.StatusPeerRelay || sim.client.RemoteIP() != sim.amp1.EP.PublicAddr().Addr() {
		t.Fatalf("initial status=%q remote=%v, want peer-relay on AMP-1 (%v)",
			st, sim.client.RemoteIP(), sim.amp1.EP.PublicAddr().Addr())
	}
	if err := sim.echoTCP(ctx, "amp1-before-blackhole"); err != nil {
		t.Fatalf("echoTCP before blackhole: %v", err)
	}

	// Enable healthy AMP-2 (same 25ms latency as AMP-1 had before crash), then
	// hard-blackhole AMP-1 mid-session while traffic is actively pumped.
	sim.amp2.Enabled.Store(true)
	blackholedAt := time.Now()
	sim.BlackholeAMP(sim.amp1, true)

	stopPump := sim.startTrafficPumper(ctx)
	defer stopPump()

	// Wait up to 10s (>= 3x PeerRelayProbeTimeout 3s + probeDelay 200ms) for
	// exit.Client to detect the dead AMP-1, mark it degraded, and switch to
	// healthy AMP-2.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if sim.client.RemoteIP() == sim.amp2.EP.PublicAddr().Addr() {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	elapsed := time.Since(blackholedAt)
	degraded := sim.getDegradedRelays()
	t.Logf("AMP-1 hard blackhole after %s: status=%q remoteIP=%v amp1=%v amp2=%v degradedRelays=%v relayCalls=%d",
		elapsed.Round(time.Millisecond), sim.client.Status(), sim.client.RemoteIP(),
		sim.amp1.EP.PublicAddr().Addr(), sim.amp2.EP.PublicAddr().Addr(),
		degraded, len(sim.getRelayCalls()))

	if sim.client.RemoteIP() != sim.amp2.EP.PublicAddr().Addr() {
		t.Fatalf("stalled on 100%%-blackholed AMP-1 for %s (status=%q remoteIP=%v degradedRelays=%v); failed to fail over to healthy AMP-2 (%v)",
			elapsed.Round(time.Millisecond), sim.client.Status(), sim.client.RemoteIP(), degraded, sim.amp2.EP.PublicAddr().Addr())
	}
	if !slices.Contains(degraded, "amp-1") {
		t.Fatalf("expected amp-1 to be marked degraded, got degradedRelays=%v", degraded)
	}
	stopPump()
	if err := sim.echoTCP(ctx, "amp2-after-failover"); err != nil {
		t.Fatalf("echoTCP on AMP-2 after failover: %v", err)
	}
}

// TestExitSimAsymmetricDownlinkLoss probes Scenario B:
// Downlink (exit -> caller) has heavy packet loss (45%) while uplink
// (caller -> exit) is clean (0% loss, 10ms latency). Verifies whether
// exit.Client / exit_porthop reacts and switches to clean AMP-1.
func TestExitSimAsymmetricDownlinkLoss(t *testing.T) {
	t.Parallel()
	opts := defaultSimOptions(502)
	opts.probeDelay = 120 * time.Millisecond
	opts.minDwell = 200 * time.Millisecond
	opts.healthInterval = 80 * time.Millisecond
	sim := newExitSim(t, opts)
	sim.amp1.Enabled.Store(false)
	sim.amp2.Enabled.Store(false)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a"})
	if err != nil {
		t.Fatalf("Select(exit-a): %v", err)
	}
	if st != exit.StatusDirectWAN {
		t.Fatalf("initial status=%q, want %q", st, exit.StatusDirectWAN)
	}
	sim.amp1.Enabled.Store(true)
	if err := sim.echoTCP(ctx, "asym-before"); err != nil {
		t.Fatalf("echoTCP before: %v", err)
	}

	// Apply 45% loss + 120ms latency ONLY on downlink (exit-a -> client).
	// Uplink (client -> exit-a) stays clean (10ms, 0% loss).
	sim.SetDirectDownlinkImpairment(sim.exitA, natlab.Impairment{
		Latency:  120 * time.Millisecond,
		LossRate: 0.45,
	})

	stopPump := sim.startTrafficPumper(ctx)
	defer stopPump()

	started := time.Now()
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		if sim.client.Status() == exit.StatusPeerRelay {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	hopped, exhausted := sim.getPortHopStats()
	t.Logf("asymmetric downlink loss after %s: status=%q remoteIP=%v portHopped=%d portHopExhausted=%d",
		time.Since(started).Round(time.Millisecond), sim.client.Status(), sim.client.RemoteIP(), hopped, exhausted)

	if sim.client.Status() != exit.StatusPeerRelay {
		t.Fatalf("did not switch to AMP-1 under 45%% asymmetric downlink loss after %s (status=%q)",
			time.Since(started).Round(time.Millisecond), sim.client.Status())
	}
	stopPump()
	if err := sim.echoTCP(ctx, "asym-via-amp1"); err != nil {
		t.Fatalf("echoTCP after switch to AMP-1: %v", err)
	}
}

// TestExitSimAsymmetricDownlinkLossLowRTT probes pure asymmetric downlink loss
// (45% downlink loss at baseline 10ms latency, clean 0% uplink loss).
func TestExitSimAsymmetricDownlinkLossLowRTT(t *testing.T) {
	t.Parallel()
	opts := defaultSimOptions(505)
	opts.probeDelay = 120 * time.Millisecond
	opts.minDwell = 200 * time.Millisecond
	opts.healthInterval = 80 * time.Millisecond
	sim := newExitSim(t, opts)
	sim.amp1.Enabled.Store(false)
	sim.amp2.Enabled.Store(false)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a"})
	if err != nil || st != exit.StatusDirectWAN {
		t.Fatalf("Select(exit-a): st=%q err=%v", st, err)
	}
	sim.amp1.Enabled.Store(true)
	if err := sim.echoTCP(ctx, "asym-lowrtt-before"); err != nil {
		t.Fatalf("echoTCP before: %v", err)
	}

	// 45% loss ONLY on downlink (exit-a -> client), keeping baseline 10ms latency
	// and clean 0% loss on uplink (client -> exit-a).
	sim.SetDirectDownlinkImpairment(sim.exitA, natlab.Impairment{
		Latency:  10 * time.Millisecond,
		LossRate: 0.45,
	})

	stopPump := sim.startTrafficPumper(ctx)
	defer stopPump()

	started := time.Now()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if sim.client.Status() == exit.StatusPeerRelay {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	hopped, exhausted := sim.getPortHopStats()
	t.Logf("asymmetric downlink 45%% loss (low RTT) after %s: status=%q remoteIP=%v portHopped=%d portHopExhausted=%d",
		time.Since(started).Round(time.Millisecond), sim.client.Status(), sim.client.RemoteIP(), hopped, exhausted)
}

// TestExitSimSilent5TupleBlackhole probes Scenario C:
// An active direct QUIC 5-tuple goes 100% blackholed (via BlackholeExistingFlows)
// while new client source ports pass cleanly and active traffic is being sent.
// Measures exact recovery time and checks whether exit_porthop triggers or
// stalls until QUIC idle timeout.
func TestExitSimSilent5TupleBlackhole(t *testing.T) {
	t.Parallel()
	opts := defaultSimOptions(503)
	opts.portHopMaxHops = 2
	opts.portHopInterval = 80 * time.Millisecond
	opts.portHopCooldown = 120 * time.Millisecond
	opts.healthInterval = 80 * time.Millisecond
	sim := newExitSim(t, opts)
	sim.amp1.Enabled.Store(false)
	sim.amp2.Enabled.Store(false)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a"})
	if err != nil {
		t.Fatalf("Select(exit-a): %v", err)
	}
	if st != exit.StatusDirectWAN {
		t.Fatalf("initial status=%q, want %q", st, exit.StatusDirectWAN)
	}
	if err := sim.echoTCP(ctx, "before-5tuple-blackhole"); err != nil {
		t.Fatalf("echoTCP before: %v", err)
	}

	// Blackhole ONLY existing 5-tuples on exit-a; fresh client source ports
	// pass cleanly at baseline 10ms latency.
	blackholedAt := time.Now()
	blocked := sim.exitA.EP.BlackholeExistingFlows()
	if len(blocked) == 0 {
		t.Fatalf("expected at least one existing client flow to blackhole")
	}

	stopPump := sim.startTrafficPumper(ctx)
	defer stopPump()

	// Wait up to 4s to see if exit_porthop recovers onto a fresh source port.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		hopped, exhausted := sim.getPortHopStats()
		if hopped >= 1 || exhausted >= 1 || sim.client.Status() == exit.StatusIdle {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	elapsed := time.Since(blackholedAt)
	hopped, exhausted := sim.getPortHopStats()
	t.Logf("silent 5-tuple blackhole after %s: status=%q portHopped=%d portHopExhausted=%d blocked=%v",
		elapsed.Round(time.Millisecond), sim.client.Status(), hopped, exhausted, blocked)

	if hopped == 0 && exhausted == 0 && sim.client.Status() != exit.StatusIdle {
		t.Fatalf("stalled for %s on 100%% silent 5-tuple blackhole: exit_porthop did NOT trigger (hopped=%d exhausted=%d status=%q)",
			elapsed.Round(time.Millisecond), hopped, exhausted, sim.client.Status())
	}
	stopPump()
	if err := sim.echoTCP(ctx, "after-5tuple-blackhole"); err != nil {
		t.Fatalf("echoTCP after 5-tuple recovery: %v", err)
	}
}

// TestExitSimMixedServerIntegration tests Scenario D:
// Full exit.MixedServer wired directly in front of sim.client over natlab:
//   - HTTP CONNECT + SOCKS5 TCP + SOCKS5 UDP through MixedServer -> natlab Exit
//   - exitroute direct vs exit rules (private/LAN + DirectHosts route direct,
//     public hosts + tunn.sh route through Exit)
//   - .tunn host blocking when DialTunn is nil (and routing when DialTunn is wired)
//   - exit-self-IP bypass (active exit RemoteIP routes direct, never loops)
//   - AMP/relay IP bypass (OnBypassIP wired into MixedServer.AddBypassIP)
//   - live exit node hot-swap (exit-a -> exit-b) and roam through MixedServer
func TestExitSimMixedServerIntegration(t *testing.T) {
	t.Parallel()
	opts := defaultSimOptions(504)
	opts.withSecondExit = true
	sim := newExitSim(t, opts)
	sim.amp2.Enabled.Store(false)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Track which addresses were dialed directly (bypassing Exit).
	var (
		directMu     sync.Mutex
		directDialed []string
	)
	recordDirect := func(addr string) {
		directMu.Lock()
		directDialed = append(directDialed, addr)
		directMu.Unlock()
	}
	hasDirectDial := func(substr string) bool {
		directMu.Lock()
		defer directMu.Unlock()
		for _, a := range directDialed {
			if strings.Contains(a, substr) {
				return true
			}
		}
		return false
	}

	// Local direct TCP echo server for verifying direct-routed targets.
	directEchoAddr := simutil.StartTCPEcho(t, "tcp", "127.0.0.1:0", "")

	// Create MixedServer wired in front of sim.client.
	mixed, err := exit.NewMixedServer(exit.MixedConfig{
		Addr:        "127.0.0.1:0",
		Client:      sim.client,
		DirectHosts: []string{"stun.l.google.com", "custom-direct.example"},
		DirectDial: func(dctx context.Context, network, addr string) (net.Conn, error) {
			recordDirect(addr)
			var d net.Dialer
			return d.DialContext(dctx, "tcp", directEchoAddr)
		},
		ResolveDirect: func(_ context.Context, host string) ([]netip.Addr, error) {
			return []netip.Addr{echoTargetIP}, nil
		},
		ListenDirectUDP: func() (net.PacketConn, error) {
			return simutil.NewEchoPacketConn(""), nil
		},
		Log: &sim.logBuf,
	})
	if err != nil {
		t.Fatalf("NewMixedServer: %v", err)
	}
	ln, err := mixed.Listen()
	if err != nil {
		t.Fatalf("mixed.Listen: %v", err)
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- mixed.Serve(ln) }()
	t.Cleanup(func() {
		_ = mixed.Close()
		<-serveDone
	})
	proxyAddr := ln.Addr().String()

	// Select exit-a over direct-wan (temporarily disable AMPs so -race CPU
	// contention cannot race past WanWindow before the direct test steps).
	sim.amp1.Enabled.Store(false)
	sim.amp2.Enabled.Store(false)
	st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a"})
	if err != nil || st != exit.StatusDirectWAN {
		t.Fatalf("Select(exit-a): st=%q err=%v", st, err)
	}
	sim.amp1.Enabled.Store(true)

	// 1. HTTP CONNECT to public host routes through Exit (not direct).
	sim.wan.ResetStats()
	if err := proxyHTTPConnectEcho(proxyAddr, echoTargetHost+":9000", "http-connect-exit"); err != nil {
		t.Fatalf("HTTP CONNECT via exit: %v", err)
	}
	if hasDirectDial(echoTargetHost) {
		t.Fatalf("public host %s should route through exit, not direct", echoTargetHost)
	}
	if got := sim.wan.StatsTo(sim.exitA.EP.PublicAddr()); got.DeliveredPackets == 0 {
		t.Fatalf("expected HTTP CONNECT traffic to flow over natlab exit-a, got %+v", got)
	}

	// 2. tunn.sh routes through Exit (not bypassed direct).
	if err := proxyHTTPConnectEcho(proxyAddr, "tunn.sh:443", "tunn-sh-via-exit"); err != nil {
		t.Fatalf("HTTP CONNECT tunn.sh via exit: %v", err)
	}
	if hasDirectDial("tunn.sh") {
		t.Fatalf("tunn.sh should route through exit in MixedServer, not direct")
	}

	// 3. SOCKS5 TCP to public host routes through Exit.
	if err := proxySOCKS5TCPEcho(proxyAddr, echoTargetHost, 9000, "socks5-tcp-exit"); err != nil {
		t.Fatalf("SOCKS5 TCP via exit: %v", err)
	}

	// 4. SOCKS5 UDP ASSOCIATE to public IP routes through Exit.
	if err := proxySOCKS5UDPEcho(proxyAddr, echoTargetIP, 9000, "socks5-udp-exit"); err != nil {
		t.Fatalf("SOCKS5 UDP via exit: %v", err)
	}

	// 5. DirectHosts (STUN + custom direct host) and private/LAN IPs route direct.
	for _, target := range []string{"stun.l.google.com:3478", "custom-direct.example:443", "192.168.1.50:80"} {
		if err := proxyHTTPConnectEcho(proxyAddr, target, "direct-ok"); err != nil {
			t.Fatalf("HTTP CONNECT direct target %s: %v", target, err)
		}
		host, _, _ := net.SplitHostPort(target)
		if !hasDirectDial(host) {
			t.Fatalf("expected %s to route direct; directDialed=%v", target, directDialed)
		}
	}

	// 6. .tunn hosts are blocked when DialTunn is nil (including multi-label .tunn),
	// and self-proxy targets (proxy's own loopback port) are rejected to prevent loops.
	for _, badTunn := range []string{"exit-a.tunn:22", "foo.bar.tunn:80", ".tunn:80", proxyAddr} {
		if err := proxyHTTPConnectEcho(proxyAddr, badTunn, "should-fail"); err == nil {
			t.Fatalf("expected target %s to be rejected", badTunn)
		}
	}

	// 7. exit-self-IP bypass: active exit's own RemoteIP routes direct (never loops).
	exitAIP := sim.client.RemoteIP()
	if !exitAIP.IsValid() {
		t.Fatalf("expected valid exit-a RemoteIP")
	}
	if !mixed.IsBypassIP(exitAIP) {
		t.Fatalf("expected MixedServer.IsBypassIP(exit-a %v) == true", exitAIP)
	}
	if err := proxyHTTPConnectEcho(proxyAddr, fmt.Sprintf("%s:443", exitAIP), "exit-self-direct"); err != nil {
		t.Fatalf("HTTP CONNECT to exit-self-IP %v: %v", exitAIP, err)
	}
	if !hasDirectDial(exitAIP.String()) {
		t.Fatalf("expected exit-self-IP %v to route direct (no self-loop); directDialed=%v", exitAIP, directDialed)
	}

	// 8. AMP/relay IP bypass: degrade direct -> switch to AMP-1 -> feed bypass IPs
	// into MixedServer.AddBypassIP -> verify AMP-1 IP routes direct.
	sim.SetDirectImpairment(sim.exitA, natlab.Impairment{
		Latency:  130 * time.Millisecond,
		LossRate: 0.05,
	})
	stopPump := sim.startTrafficPumper(ctx)
	defer stopPump()
	simutil.WaitUntil(t, 8*time.Second, "switch to AMP-1 for bypass check", func() bool {
		return sim.client.Status() == exit.StatusPeerRelay
	})
	stopPump()

	for _, ip := range sim.bypassIPList() {
		mixed.AddBypassIP(ip)
	}
	amp1IP := sim.amp1.EP.PublicAddr().Addr()
	if !mixed.IsBypassIP(amp1IP) {
		t.Fatalf("expected AMP-1 IP %v in MixedServer bypass set", amp1IP)
	}
	if err := proxyHTTPConnectEcho(proxyAddr, fmt.Sprintf("%s:443", amp1IP), "amp-bypass-direct"); err != nil {
		t.Fatalf("HTTP CONNECT to AMP-1 IP %v: %v", amp1IP, err)
	}
	if !hasDirectDial(amp1IP.String()) {
		t.Fatalf("expected AMP-1 IP %v to route direct; directDialed=%v", amp1IP, directDialed)
	}

	// 9. Live exit node hot-swap (exit-a -> exit-b) through MixedServer without
	// restarting MixedServer.
	sim.SetDirectImpairment(sim.exitA, natlab.Impairment{Latency: 10 * time.Millisecond})
	sim.amp1.Enabled.Store(false)
	if st, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-b"}); err != nil || st != exit.StatusDirectWAN {
		t.Fatalf("Select(exit-b): st=%q err=%v", st, err)
	}
	sim.amp1.Enabled.Store(true)
	sim.wan.ResetStats()
	if err := proxyHTTPConnectEcho(proxyAddr, echoTargetHost+":9000", "after-swap-exit-b"); err != nil {
		t.Fatalf("HTTP CONNECT after swap to exit-b: %v", err)
	}
	if got := sim.wan.StatsTo(sim.exitB.EP.PublicAddr()); got.DeliveredPackets == 0 {
		t.Fatalf("expected traffic to exit-b after swap, got %+v", got)
	}

	// 10. Roam (Rebind + Reset) through MixedServer transparently redials on next request.
	sim.RebindClientSockets()
	sim.client.Reset()
	if err := proxySOCKS5TCPEcho(proxyAddr, echoTargetHost, 9000, "after-roam-socks5"); err != nil {
		t.Fatalf("SOCKS5 TCP after roam: %v", err)
	}
}

func proxyHTTPConnectEcho(proxyAddr, target, msg string) error {
	conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(4 * time.Second))

	req := fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	if _, err := io.WriteString(conn, req); err != nil {
		return err
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("CONNECT %s status=%d", target, resp.StatusCode)
	}
	if _, err := conn.Write([]byte(msg)); err != nil {
		return err
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(br, buf); err != nil {
		return err
	}
	if string(buf) != msg {
		return fmt.Errorf("CONNECT echo mismatch: got %q want %q", buf, msg)
	}
	return nil
}

func proxySOCKS5TCPEcho(proxyAddr, host string, port uint16, msg string) error {
	conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(4 * time.Second))

	// Greeting: VER=5, NMETHODS=1, NOAUTH=0.
	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return err
	}
	var gResp [2]byte
	if _, err := io.ReadFull(conn, gResp[:]); err != nil {
		return err
	}
	if gResp != [2]byte{0x05, 0x00} {
		return fmt.Errorf("SOCKS5 greeting failed: %x", gResp)
	}

	// CONNECT domain request.
	req := make([]byte, 0, 7+len(host))
	req = append(req, 0x05, 0x01, 0x00, 0x03, byte(len(host)))
	req = append(req, host...)
	req = binary.BigEndian.AppendUint16(req, port)
	if _, err := conn.Write(req); err != nil {
		return err
	}

	var rHdr [4]byte
	if _, err := io.ReadFull(conn, rHdr[:]); err != nil {
		return err
	}
	if rHdr[1] != 0x00 {
		return fmt.Errorf("SOCKS5 CONNECT rejected: rep=0x%02x", rHdr[1])
	}
	// Consume BND.ADDR + BND.PORT.
	switch rHdr[3] {
	case 0x01:
		var skip [6]byte
		if _, err := io.ReadFull(conn, skip[:]); err != nil {
			return err
		}
	case 0x04:
		var skip [18]byte
		if _, err := io.ReadFull(conn, skip[:]); err != nil {
			return err
		}
	}

	if _, err := conn.Write([]byte(msg)); err != nil {
		return err
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, buf); err != nil {
		return err
	}
	if string(buf) != msg {
		return fmt.Errorf("SOCKS5 TCP echo mismatch: got %q want %q", buf, msg)
	}
	return nil
}

func proxySOCKS5UDPEcho(proxyAddr string, dstIP netip.Addr, dstPort uint16, msg string) error {
	ctrl, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
	if err != nil {
		return err
	}
	defer ctrl.Close()
	_ = ctrl.SetDeadline(time.Now().Add(4 * time.Second))

	if _, err := ctrl.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return err
	}
	var gResp [2]byte
	if _, err := io.ReadFull(ctrl, gResp[:]); err != nil {
		return err
	}
	if gResp != [2]byte{0x05, 0x00} {
		return fmt.Errorf("SOCKS5 UDP greeting failed: %x", gResp)
	}

	// UDP ASSOCIATE with 0.0.0.0:0.
	if _, err := ctrl.Write([]byte{0x05, 0x03, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
		return err
	}
	var rHdr [4]byte
	if _, err := io.ReadFull(ctrl, rHdr[:]); err != nil {
		return err
	}
	if rHdr[1] != 0x00 || rHdr[3] != 0x01 {
		return fmt.Errorf("SOCKS5 UDP ASSOCIATE failed: hdr=%x", rHdr)
	}
	var bnd [6]byte
	if _, err := io.ReadFull(ctrl, bnd[:]); err != nil {
		return err
	}
	relayIP := netip.AddrFrom4([4]byte(bnd[:4]))
	relayPort := binary.BigEndian.Uint16(bnd[4:6])

	udpConn, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(netip.AddrPortFrom(relayIP, relayPort)))
	if err != nil {
		return err
	}
	defer udpConn.Close()

	// SOCKS5 UDP header: RSV(2)=0, FRAG=0, ATYP=1(IPv4), DST.ADDR(4), DST.PORT(2), DATA.
	ip4 := dstIP.As4()
	pkt := make([]byte, 0, 10+len(msg))
	pkt = append(pkt, 0x00, 0x00, 0x00, 0x01)
	pkt = append(pkt, ip4[:]...)
	pkt = binary.BigEndian.AppendUint16(pkt, dstPort)
	pkt = append(pkt, msg...)

	dl := time.Now().Add(4 * time.Second)
	const attemptTimeout = 500 * time.Millisecond
	buf := make([]byte, 2048)
	for {
		now := time.Now()
		if !now.Before(dl) {
			return context.DeadlineExceeded
		}
		attemptDL := now.Add(attemptTimeout)
		if dl.Before(attemptDL) {
			attemptDL = dl
		}
		_ = udpConn.SetDeadline(attemptDL)
		if _, err := udpConn.Write(pkt); err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() && time.Now().Before(dl) {
				continue
			}
			return err
		}
		n, err := udpConn.Read(buf)
		if err == nil {
			if n < 10 {
				return fmt.Errorf("short SOCKS5 UDP reply: %d bytes", n)
			}
			payload := buf[10:n]
			if !bytes.Equal(payload, []byte(msg)) {
				return fmt.Errorf("SOCKS5 UDP echo mismatch: got %q want %q", payload, msg)
			}
			return nil
		}
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() && time.Now().Before(dl) {
			continue
		}
		return err
	}
}
