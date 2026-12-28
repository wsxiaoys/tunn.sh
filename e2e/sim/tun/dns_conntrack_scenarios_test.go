//go:build !windows

package tunsim

import (
	"bufio"
	"context"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"tunn.sh/e2e/sim/simutil"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/tun"
)

func closeSimPromptly(t *testing.T, sim *tunSim, timeout time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		sim.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		t.Fatalf("sim.Close() did not complete within %s", timeout)
	}
}

// TestTunSimDNSFaultsAndRecovery verifies upstream DNS fault handling
// (SERVFAIL, NXDOMAIN, REFUSED, Slow, Hang, and per-domain faults) on
// ActionDirect paths while confirming Fake-IP ActionExit resolution stays
// unaffected, concurrent Hang bursts do not wedge the engine, recovery is
// immediate, and Close() tears down cleanly even with hung upstream queries.
func TestTunSimDNSFaultsAndRecovery(t *testing.T) {
	t.Parallel()

	sim := newTunSim(t, defaultTunSimOptions(601))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	sim.withAMPsDisabled(func() {
		if _, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.HostKeyLine}); err != nil {
			t.Fatalf("Select(exit-a): %v", err)
		}
	})

	// 1. Global SERVFAIL, NXDOMAIN, REFUSED on ActionDirect domain (direct.example),
	// while ActionExit domain (echo.example) still resolves cleanly via Fake-IP.
	for _, tc := range []struct {
		name      string
		fault     dnsFaultMode
		wantRCode dnsmessage.RCode
	}{
		{"SERVFAIL", dnsFaultSERVFAIL, dnsmessage.RCodeServerFailure},
		{"NXDOMAIN", dnsFaultNXDOMAIN, dnsmessage.RCodeNameError},
		{"REFUSED", dnsFaultREFUSED, dnsmessage.RCodeRefused},
	} {
		sim.upstreamDNS.SetFault(tc.fault)

		ip, rcode, err := sim.clientStack.queryDNSAWithRCode(ctx, directTestHost)
		if err != nil {
			t.Fatalf("%s: queryDNSAWithRCode(%s) err=%v", tc.name, directTestHost, err)
		}
		if rcode != tc.wantRCode {
			t.Fatalf("%s: rcode=%v, want %v (ip=%v)", tc.name, rcode, tc.wantRCode, ip)
		}
		if ip.IsValid() {
			t.Fatalf("%s: expected no answer IP, got %v", tc.name, ip)
		}

		// Fake-IP domain under ModeAll must NOT be affected by upstream DNS faults.
		fakeIP, fakeRCode, err := sim.clientStack.queryDNSAWithRCode(ctx, publicEchoHost)
		if err != nil || fakeRCode != dnsmessage.RCodeSuccess || !tun.DefaultFakeIPPrefix.Contains(fakeIP) {
			t.Fatalf("%s: Fake-IP query(%s) = ip=%v rcode=%v err=%v", tc.name, publicEchoHost, fakeIP, fakeRCode, err)
		}
	}

	// 2. Slow upstream DNS succeeds after the injected delay.
	sim.upstreamDNS.SetFault(dnsFaultSlow(80 * time.Millisecond))
	slowStart := time.Now()
	slowIP, slowRCode, err := sim.clientStack.queryDNSAWithRCode(ctx, directTestHost)
	slowElapsed := time.Since(slowStart)
	if err != nil || slowRCode != dnsmessage.RCodeSuccess || slowIP != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("slow DNS(%s): ip=%v rcode=%v err=%v", directTestHost, slowIP, slowRCode, err)
	}
	if slowElapsed < 60*time.Millisecond {
		t.Fatalf("slow DNS returned too quickly: %s", slowElapsed)
	}
	sim.upstreamDNS.SetFault(dnsFaultNone)

	// 3. ModeBypass (CN) + per-domain fault on baidu.com leaves direct.example healthy.
	sim.eng.SetRoutePolicy(exitroute.Policy{Mode: exitroute.ModeBypass, Code: 86})
	sim.upstreamDNS.SetDomainFault(cnBypassHost, dnsFaultSERVFAIL)

	cnIP, cnRCode, err := sim.clientStack.queryDNSAWithRCode(ctx, cnBypassHost)
	if err != nil || cnRCode != dnsmessage.RCodeServerFailure || cnIP.IsValid() {
		t.Fatalf("per-domain SERVFAIL(%s): ip=%v rcode=%v err=%v", cnBypassHost, cnIP, cnRCode, err)
	}
	dirIP, dirRCode, err := sim.clientStack.queryDNSAWithRCode(ctx, directTestHost)
	if err != nil || dirRCode != dnsmessage.RCodeSuccess || dirIP != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("unaffected direct(%s): ip=%v rcode=%v err=%v", directTestHost, dirIP, dirRCode, err)
	}
	sim.upstreamDNS.ClearDomainFaults()

	// 4. Hang fault + concurrent burst testing in-flight DNS semaphore pressure.
	// Use 24 concurrent hanging queries (< defaultMaxInFlightDNS=64) so Fake-IP
	// and post-recovery queries remain responsive.
	sim.upstreamDNS.SetFault(dnsFaultHang)
	var hangWG sync.WaitGroup
	var timedOut atomic.Int32
	for i := 0; i < 24; i++ {
		hangWG.Add(1)
		dom := directTestHost
		if i%2 == 1 {
			dom = cnBypassHost
		}
		go func(domain string) {
			defer hangWG.Done()
			qctx, qcancel := context.WithTimeout(ctx, 200*time.Millisecond)
			defer qcancel()
			_, _, qerr := sim.clientStack.queryDNSAWithRCode(qctx, domain)
			if qerr != nil {
				timedOut.Add(1)
			}
		}(dom)
	}
	// While the Hang burst is active, Fake-IP resolution for echo.example must still succeed.
	fakeIPDuringHang, fakeRCode, err := sim.clientStack.queryDNSAWithRCode(ctx, publicEchoHost)
	if err != nil || fakeRCode != dnsmessage.RCodeSuccess || !tun.DefaultFakeIPPrefix.Contains(fakeIPDuringHang) {
		t.Fatalf("Fake-IP during Hang: ip=%v rcode=%v err=%v", fakeIPDuringHang, fakeRCode, err)
	}
	hangWG.Wait()
	if timedOut.Load() != 24 {
		t.Fatalf("expected all 24 Hang DNS queries to time out, got %d", timedOut.Load())
	}

	// 5. Recover upstream DNS -> direct DNS + TCP + UDP and exit TCP + UDP immediately succeed.
	sim.upstreamDNS.SetFault(dnsFaultNone)
	recDirectIP, recRCode, err := sim.clientStack.queryDNSAWithRCode(ctx, cnBypassHost)
	if err != nil || recRCode != dnsmessage.RCodeSuccess || recDirectIP != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("recovered DNS(%s): ip=%v rcode=%v err=%v", cnBypassHost, recDirectIP, recRCode, err)
	}
	directTCPPort := netip.MustParseAddrPort(sim.directTCPV4Addr).Port()
	if got, err := sim.tunEchoTCP(ctx, recDirectIP, directTCPPort, "rec-direct-tcp"); err != nil || got != "direct:rec-direct-tcp" {
		t.Fatalf("recovered direct TCP: got=%q err=%v", got, err)
	}
	if got, err := sim.tunEchoUDP(ctx, recDirectIP, sim.directUDPV4Addr.Port(), "rec-direct-udp"); err != nil || got != "direct:rec-direct-udp" {
		t.Fatalf("recovered direct UDP: got=%q err=%v", got, err)
	}
	if got, err := sim.tunEchoTCP(ctx, fakeIPDuringHang, echoPort, "rec-exit-tcp"); err != nil || got != "exit-a:rec-exit-tcp" {
		t.Fatalf("recovered exit TCP: got=%q err=%v", got, err)
	}
	if got, err := sim.tunEchoUDP(ctx, fakeIPDuringHang, echoPort, "rec-exit-udp"); err != nil || got != "exit-a:rec-exit-udp" {
		t.Fatalf("recovered exit UDP: got=%q err=%v", got, err)
	}

	// 6. Trigger a few more hanging queries right before Close() to verify Close()
	// unblocks in-flight upstream DNS queries promptly without deadlocking.
	sim.upstreamDNS.SetFault(dnsFaultHang)
	for i := 0; i < 4; i++ {
		go func() {
			qctx, qcancel := context.WithTimeout(ctx, 2*time.Second)
			defer qcancel()
			_, _, _ = sim.clientStack.queryDNSAWithRCode(qctx, directTestHost)
		}()
	}
	time.Sleep(30 * time.Millisecond)

	if q, leaked := sim.upstreamDNS.HasTunnQuery(); leaked {
		t.Fatalf("leaked .tunn query %q to upstream DNS", q)
	}
	sim.osRouter.AssertNoLoops(t, "dns-faults-final")
	closeSimPromptly(t, sim, 5*time.Second)

	simutil.WaitUntil(t, 3*time.Second, "all sessions reaped after DNS fault test", func() bool {
		st := sim.eng.Stats()
		return sim.exitA.Srv.ActiveUDPSessions() == 0 && st.ActiveUDP == 0 && st.ActiveTCP == 0
	})
}

// TestTunSimFakeIPPoolChurnAndEviction configures a small Fake-IP LRU pool
// (capacity 16) and drives 64 unique hostnames (4x capacity) through DNS, TCP,
// and UDP echo, confirming LRU IP reuse, zero routing loops, zero .tunn DNS
// leaks, and clean re-resolution of previously evicted hostnames.
func TestTunSimFakeIPPoolChurnAndEviction(t *testing.T) {
	t.Parallel()

	opts := defaultTunSimOptions(602)
	opts.fakeIPPoolSize = 16
	sim := newTunSim(t, opts)

	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()

	sim.withAMPsDisabled(func() {
		if _, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.HostKeyLine}); err != nil {
			t.Fatalf("Select(exit-a): %v", err)
		}
	})

	const totalDomains = 64
	seenIPs := make(map[netip.Addr]int)
	assigned := make([]netip.Addr, totalDomains)

	for i := 0; i < totalDomains; i++ {
		dom := fmt.Sprintf("host-%d.churn.example", i)
		ip, err := sim.clientStack.queryDNSA(ctx, dom)
		if err != nil {
			t.Fatalf("queryDNSA(%s): %v", dom, err)
		}
		if !tun.DefaultFakeIPPrefix.Contains(ip) {
			t.Fatalf("DNS(%s) = %v, want Fake-IP in %v", dom, ip, tun.DefaultFakeIPPrefix)
		}
		assigned[i] = ip
		seenIPs[ip]++

		tcpPayload := fmt.Sprintf("churn-tcp-%d", i)
		gotTCP, err := sim.tunEchoTCP(ctx, ip, echoPort, tcpPayload)
		if err != nil || gotTCP != "exit-a:"+tcpPayload {
			t.Fatalf("domain %s (%v) TCP echo = %q, err=%v", dom, ip, gotTCP, err)
		}
		udpPayload := fmt.Sprintf("churn-udp-%d", i)
		gotUDP, err := sim.tunEchoUDP(ctx, ip, echoPort, udpPayload)
		if err != nil || gotUDP != "exit-a:"+udpPayload {
			t.Fatalf("domain %s (%v) UDP echo = %q, err=%v", dom, ip, gotUDP, err)
		}
	}

	if len(seenIPs) > opts.fakeIPPoolSize {
		t.Fatalf("Fake-IP pool exceeded capacity: saw %d distinct IPs, capacity=%d", len(seenIPs), opts.fakeIPPoolSize)
	}
	if len(seenIPs) < opts.fakeIPPoolSize {
		t.Fatalf("expected pool to fill to capacity %d, saw only %d distinct IPs", opts.fakeIPPoolSize, len(seenIPs))
	}

	// Re-query previously evicted early domains and verify clean re-allocation + TCP/UDP traffic.
	for i := 0; i < 4; i++ {
		dom := fmt.Sprintf("host-%d.churn.example", i)
		ip, err := sim.clientStack.queryDNSA(ctx, dom)
		if err != nil {
			t.Fatalf("re-queryDNSA(%s): %v", dom, err)
		}
		if !tun.DefaultFakeIPPrefix.Contains(ip) {
			t.Fatalf("re-query DNS(%s) = %v, want Fake-IP", dom, ip)
		}
		gotTCP, err := sim.tunEchoTCP(ctx, ip, echoPort, fmt.Sprintf("recheck-tcp-%d", i))
		if err != nil || gotTCP != fmt.Sprintf("exit-a:recheck-tcp-%d", i) {
			t.Fatalf("re-query TCP(%s, %v) = %q, err=%v", dom, ip, gotTCP, err)
		}
		gotUDP, err := sim.tunEchoUDP(ctx, ip, echoPort, fmt.Sprintf("recheck-udp-%d", i))
		if err != nil || gotUDP != fmt.Sprintf("exit-a:recheck-udp-%d", i) {
			t.Fatalf("re-query UDP(%s, %v) = %q, err=%v", dom, ip, gotUDP, err)
		}
	}

	// Query a .tunn domain under churn and confirm zero .tunn leak to upstream DNS.
	tunnIP, err := sim.clientStack.queryDNSA(ctx, "churn-node.tunn")
	if err != nil || !tun.DefaultFakeIPPrefix.Contains(tunnIP) {
		t.Fatalf("queryDNSA(churn-node.tunn) = %v, err=%v", tunnIP, err)
	}
	if q, leaked := sim.upstreamDNS.HasTunnQuery(); leaked {
		t.Fatalf("leaked .tunn query %q to upstream DNS", q)
	}
	sim.osRouter.AssertNoLoops(t, "fakeip-churn-final")
	closeSimPromptly(t, sim, 5*time.Second)

	simutil.WaitUntil(t, 3*time.Second, "all sessions reaped after Fake-IP churn", func() bool {
		st := sim.eng.Stats()
		return sim.exitA.Srv.ActiveUDPSessions() == 0 && st.ActiveUDP == 0 && st.ActiveTCP == 0
	})
}

// TestTunSimUDPConntrackSaturationAndIdleReap opens 44 concurrent UDP sockets
// across both exit and direct paths with a short UDP idle timeout (300ms),
// verifies all bursts succeed, waits for both tun.Engine and exit.Server idle
// reapers to reclaim all sessions, and confirms fresh UDP sessions work cleanly.
func TestTunSimUDPConntrackSaturationAndIdleReap(t *testing.T) {
	t.Parallel()

	opts := defaultTunSimOptions(603)
	opts.udpIdleTimeout = 300 * time.Millisecond
	opts.maxUDPSessions = 64
	sim := newTunSim(t, opts)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	sim.withAMPsDisabled(func() {
		if _, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.HostKeyLine}); err != nil {
			t.Fatalf("Select(exit-a): %v", err)
		}
	})

	fakeIP, err := sim.clientStack.queryDNSA(ctx, publicEchoHost)
	if err != nil || !tun.DefaultFakeIPPrefix.Contains(fakeIP) {
		t.Fatalf("queryDNSA(%s) = %v, err=%v", publicEchoHost, fakeIP, err)
	}
	directIP, err := sim.clientStack.queryDNSA(ctx, directTestHost)
	if err != nil || directIP != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("queryDNSA(%s) = %v, err=%v", directTestHost, directIP, err)
	}

	const exitSockets = 22
	const directSockets = 22
	const totalSockets = exitSockets + directSockets

	var wg sync.WaitGroup
	errCh := make(chan error, totalSockets)
	conns := make([]interface{ Close() error }, totalSockets)

	runBurst := func(idx int, dstIP netip.Addr, dstPort uint16, wantPrefix string) {
		defer wg.Done()
		c, err := sim.clientStack.dialUDP(dstIP, dstPort)
		if err != nil {
			errCh <- fmt.Errorf("socket %d dialUDP(%v:%d): %w", idx, dstIP, dstPort, err)
			return
		}
		conns[idx] = c
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 2048)
		for pkt := 0; pkt < 3; pkt++ {
			msg := fmt.Sprintf("sock-%d-pkt-%d", idx, pkt)
			if _, err := c.Write([]byte(msg)); err != nil {
				errCh <- fmt.Errorf("socket %d write %d: %w", idx, pkt, err)
				return
			}
			n, err := c.Read(buf)
			if err != nil {
				errCh <- fmt.Errorf("socket %d read %d: %w", idx, pkt, err)
				return
			}
			if got, want := string(buf[:n]), wantPrefix+msg; got != want {
				errCh <- fmt.Errorf("socket %d pkt %d = %q, want %q", idx, pkt, got, want)
				return
			}
		}
	}

	for i := 0; i < exitSockets; i++ {
		wg.Add(1)
		go runBurst(i, fakeIP, echoPort, "exit-a:")
	}
	for i := 0; i < directSockets; i++ {
		wg.Add(1)
		go runBurst(exitSockets+i, directIP, sim.directUDPV4Addr.Port(), "direct:")
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent UDP burst error: %v", err)
	}
	for _, c := range conns {
		if c != nil {
			_ = c.Close()
		}
	}

	if st := sim.eng.Stats(); st.TotalUDP < totalSockets {
		t.Fatalf("expected at least %d total UDP sessions, got %+v", totalSockets, st)
	}

	// Let all sessions go idle and verify BOTH tun.Engine and exit.Server idle
	// reapers reclaim every session without closing the engine.
	simutil.WaitUntil(t, 4*time.Second, "idle reap of all tun.Engine and exit.Server UDP sessions", func() bool {
		return sim.eng.Stats().ActiveUDP == 0 && sim.exitA.Srv.ActiveUDPSessions() == 0
	})

	// Fresh UDP sessions on both paths must work cleanly after full idle reap.
	if got, err := sim.tunEchoUDP(ctx, fakeIP, echoPort, "post-reap-exit"); err != nil || got != "exit-a:post-reap-exit" {
		t.Fatalf("post-reap exit UDP = %q, err=%v", got, err)
	}
	if got, err := sim.tunEchoUDP(ctx, directIP, sim.directUDPV4Addr.Port(), "post-reap-direct"); err != nil || got != "direct:post-reap-direct" {
		t.Fatalf("post-reap direct UDP = %q, err=%v", got, err)
	}

	sim.osRouter.AssertNoLoops(t, "udp-conntrack-reap-final")
	closeSimPromptly(t, sim, 5*time.Second)

	simutil.WaitUntil(t, 3*time.Second, "all sessions reaped after Close", func() bool {
		st := sim.eng.Stats()
		return sim.exitA.Srv.ActiveUDPSessions() == 0 && st.ActiveUDP == 0 && st.ActiveTCP == 0
	})
}

// TestTunSimLongLivedStreamsAcrossSwitchAndClose opens long-lived bidirectional
// TCP streams and a long-lived UDP session, then drives mid-stream policy
// hot-swaps, exit node switches, and client roams. It verifies zero byte
// corruption on all received chunks, clean convergence on the new exit, and
// prompt Close() with zero leaked sessions.
func TestTunSimLongLivedStreamsAcrossSwitchAndClose(t *testing.T) {
	t.Parallel()

	sim := newTunSim(t, defaultTunSimOptions(604))
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()

	sim.withAMPsDisabled(func() {
		if _, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.HostKeyLine}); err != nil {
			t.Fatalf("Select(exit-a): %v", err)
		}
	})

	fakeIP, err := sim.clientStack.queryDNSA(ctx, publicEchoHost)
	if err != nil || !tun.DefaultFakeIPPrefix.Contains(fakeIP) {
		t.Fatalf("queryDNSA(%s) = %v, err=%v", publicEchoHost, fakeIP, err)
	}
	directIP, err := sim.clientStack.queryDNSA(ctx, directTestHost)
	if err != nil || directIP != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("queryDNSA(%s) = %v, err=%v", directTestHost, directIP, err)
	}
	directTCPPort := netip.MustParseAddrPort(sim.directTCPV4Addr).Port()

	streamCtx, streamCancel := context.WithCancel(ctx)
	var (
		streamWG      sync.WaitGroup
		corruptMu     sync.Mutex
		corruptions   []string
		directChunks  atomic.Int32
		exitChunks    atomic.Int32
		udpEchoChunks atomic.Int32
	)
	recordCorruption := func(msg string) {
		corruptMu.Lock()
		corruptions = append(corruptions, msg)
		corruptMu.Unlock()
	}

	// Start 2 long-lived exit TCP streams and 1 long-lived direct TCP stream.
	startLongTCP := func(name string, dstIP netip.Addr, dstPort uint16, allowedPrefixes []string, counter *atomic.Int32) {
		streamWG.Add(1)
		go func() {
			defer streamWG.Done()
			c, err := sim.clientStack.dialTCP(streamCtx, dstIP, dstPort)
			if err != nil {
				return
			}
			defer c.Close()
			stopClose := context.AfterFunc(streamCtx, func() { _ = c.Close() })
			defer stopClose()

			reader := bufio.NewReader(c)
			for seq := 0; seq < 40; seq++ {
				if streamCtx.Err() != nil {
					return
				}
				payload := fmt.Sprintf("%s-chunk-%03d", name, seq)
				_ = c.SetDeadline(time.Now().Add(1500 * time.Millisecond))
				if _, err := c.Write([]byte(payload + "\n")); err != nil {
					return
				}
				line, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				got := strings.TrimSuffix(line, "\n")
				matched := false
				for _, pfx := range allowedPrefixes {
					if got == pfx+payload {
						matched = true
						break
					}
				}
				if !matched {
					recordCorruption(fmt.Sprintf("%s seq=%d: got=%q want prefix in %v + %q", name, seq, got, allowedPrefixes, payload))
					return
				}
				counter.Add(1)
				select {
				case <-streamCtx.Done():
					return
				case <-time.After(20 * time.Millisecond):
				}
			}
		}()
	}

	startLongTCP("exit-tcp-1", fakeIP, echoPort, []string{"exit-a:", "exit-b:"}, &exitChunks)
	startLongTCP("exit-tcp-2", fakeIP, echoPort, []string{"exit-a:", "exit-b:"}, &exitChunks)
	startLongTCP("direct-tcp", directIP, directTCPPort, []string{"direct:"}, &directChunks)

	// Start 1 long-lived UDP session through exit.
	streamWG.Add(1)
	go func() {
		defer streamWG.Done()
		c, err := sim.clientStack.dialUDP(fakeIP, echoPort)
		if err != nil {
			return
		}
		defer c.Close()
		stopClose := context.AfterFunc(streamCtx, func() { _ = c.Close() })
		defer stopClose()

		buf := make([]byte, 2048)
		// Echoes of payloads already sent: after a mid-stream switch a reply
		// for an earlier seq can arrive late, and a single 300ms read window
		// under -race contention would then read that stale echo against the
		// next seq and misreport it as byte corruption. Drain late echoes and
		// keep reading until THIS seq's echo arrives (or the deadline passes).
		sentEchoes := make(map[string]bool)
		for seq := 0; seq < 40; seq++ {
			if streamCtx.Err() != nil {
				return
			}
			payload := fmt.Sprintf("long-udp-%03d", seq)
			if _, err := c.Write([]byte(payload)); err != nil {
				return
			}
			wantA, wantB := "exit-a:"+payload, "exit-b:"+payload
			sentEchoes[wantA] = true
			sentEchoes[wantB] = true
			deadline := time.Now().Add(2 * time.Second)
			for {
				if streamCtx.Err() != nil {
					return
				}
				remain := time.Until(deadline)
				if remain <= 0 {
					break
				}
				_ = c.SetReadDeadline(time.Now().Add(remain))
				n, err := c.Read(buf)
				if err != nil {
					break
				}
				got := string(buf[:n])
				if got == wantA || got == wantB {
					udpEchoChunks.Add(1)
					break
				}
				if sentEchoes[got] {
					continue // late echo of an earlier seq; drain it
				}
				recordCorruption(fmt.Sprintf("long-udp seq=%d: got=%q", seq, got))
				return
			}
			select {
			case <-streamCtx.Done():
				return
			case <-time.After(25 * time.Millisecond):
			}
		}
	}()

	// Wait until initial chunks are flowing on all paths before triggering mid-stream transitions.
	simutil.WaitUntil(t, 4*time.Second, "initial long-lived stream chunks", func() bool {
		return exitChunks.Load() >= 2 && directChunks.Load() >= 2 && udpEchoChunks.Load() >= 2
	})

	// Transition 1: Mid-stream policy hot-swap (ModeAll -> ModeBypass -> ModeAll).
	sim.eng.SetRoutePolicy(exitroute.Policy{Mode: exitroute.ModeBypass, Code: 86})
	time.Sleep(80 * time.Millisecond)
	sim.eng.SetRoutePolicy(exitroute.Policy{Mode: exitroute.ModeAll})
	time.Sleep(80 * time.Millisecond)

	// Transition 2: Mid-stream exit node switch (exit-a -> exit-b).
	sim.withAMPsDisabled(func() {
		if _, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-b", HostKey: sim.exitB.HostKeyLine}); err != nil {
			t.Fatalf("mid-stream Select(exit-b): %v", err)
		}
	})
	time.Sleep(80 * time.Millisecond)

	// Transition 3: Mid-stream roam (Rebind + Reset + ClearDegraded).
	sim.RebindClientSockets()
	sim.client.Reset()
	sim.dialer.ClearDegraded()

	// Verify new streams converge cleanly on exit-b.
	simutil.WaitUntil(t, 6*time.Second, "convergence on exit-b after mid-stream transitions", func() bool {
		cctx, ccancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		defer ccancel()
		newFakeIP, err := sim.clientStack.queryDNSA(cctx, publicEchoHost)
		if err != nil || !tun.DefaultFakeIPPrefix.Contains(newFakeIP) {
			return false
		}
		gotTCP, err := sim.tunEchoTCP(cctx, newFakeIP, echoPort, "post-switch-tcp")
		if err != nil || gotTCP != "exit-b:post-switch-tcp" {
			return false
		}
		gotUDP, err := sim.tunEchoUDP(cctx, newFakeIP, echoPort, "post-switch-udp")
		return err == nil && gotUDP == "exit-b:post-switch-udp"
	})

	// Cancel long-lived streams and ensure all goroutines exit cleanly without hanging.
	streamCancel()
	doneStreams := make(chan struct{})
	go func() {
		streamWG.Wait()
		close(doneStreams)
	}()
	select {
	case <-doneStreams:
	case <-time.After(5 * time.Second):
		t.Fatal("long-lived stream goroutines did not exit cleanly after cancel")
	}

	corruptMu.Lock()
	if len(corruptions) > 0 {
		t.Fatalf("detected byte corruption on long-lived streams:\n%s", strings.Join(corruptions, "\n"))
	}
	corruptMu.Unlock()

	if q, leaked := sim.upstreamDNS.HasTunnQuery(); leaked {
		t.Fatalf("leaked .tunn query %q to upstream DNS", q)
	}
	sim.osRouter.AssertNoLoops(t, "long-lived-streams-final")
	closeSimPromptly(t, sim, 5*time.Second)

	simutil.WaitUntil(t, 4*time.Second, "all sessions reaped after long-lived streams test", func() bool {
		st := sim.eng.Stats()
		return sim.exitA.Srv.ActiveUDPSessions() == 0 &&
			sim.exitB.Srv.ActiveUDPSessions() == 0 &&
			st.ActiveUDP == 0 &&
			st.ActiveTCP == 0
	})
}
