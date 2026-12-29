//go:build !windows

package tunsim

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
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

// TestTunSimDNSFaultsAndNoLoop verifies upstream DNS RCode passthrough
// (SERVFAIL, NXDOMAIN, REFUSED, and per-domain fault isolation under
// ModeBypass) while Fake-IP ActionExit resolution stays unaffected, recovery
// restores direct + exit TCP/UDP, zero .tunn queries leak upstream, and
// fakeOSRouter detects zero routing loops.
//
// Redundant heavy-sim scenarios (64-query DNS hang saturation, 64-domain
// Fake-IP LRU churn, and 44-socket UDP conntrack idle reap) are covered by
// internal/tun/dns_resilience_test.go, internal/tun/tun_test.go,
// internal/tun/udp_cone_test.go, and internal/exit/udp_test.go.
func TestTunSimDNSFaultsAndNoLoop(t *testing.T) {
	t.Parallel()

	sim := newTunSim(t, defaultTunSimOptions(601))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	sim.withAMPsDisabled(func() {
		if _, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.HostKeyLine}); err != nil {
			t.Fatalf("Select(exit-a): %v", err)
		}
	})

	// 1. Global SERVFAIL, NXDOMAIN, REFUSED on ActionDirect domain while
	// ActionExit Fake-IP resolution stays unaffected.
	var fakeIP netip.Addr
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

		ip, rcode, err := sim.clientStack.QueryDNSAWithRCode(ctx, directTestHost)
		if err != nil {
			t.Fatalf("%s: QueryDNSAWithRCode(%s) err=%v", tc.name, directTestHost, err)
		}
		if rcode != tc.wantRCode || ip.IsValid() {
			t.Fatalf("%s: ip=%v rcode=%v, want invalid IP with %v", tc.name, ip, rcode, tc.wantRCode)
		}

		var fakeRCode dnsmessage.RCode
		fakeIP, fakeRCode, err = sim.clientStack.QueryDNSAWithRCode(ctx, publicEchoHost)
		if err != nil || fakeRCode != dnsmessage.RCodeSuccess || !tun.DefaultFakeIPPrefix.Contains(fakeIP) {
			t.Fatalf("%s: Fake-IP query(%s) = ip=%v rcode=%v err=%v", tc.name, publicEchoHost, fakeIP, fakeRCode, err)
		}
	}
	sim.upstreamDNS.SetFault(dnsFaultNone)

	// 2. Per-domain SERVFAIL under ModeBypass leaves other direct domains healthy.
	sim.eng.SetRoutePolicy(exitroute.Policy{Mode: exitroute.ModeBypass, Code: 86})
	sim.upstreamDNS.SetDomainFault(cnBypassHost, dnsFaultSERVFAIL)

	if cnIP, cnRCode, err := sim.clientStack.QueryDNSAWithRCode(ctx, cnBypassHost); err != nil || cnRCode != dnsmessage.RCodeServerFailure || cnIP.IsValid() {
		t.Fatalf("per-domain SERVFAIL(%s): ip=%v rcode=%v err=%v", cnBypassHost, cnIP, cnRCode, err)
	}
	if dirIP, dirRCode, err := sim.clientStack.QueryDNSAWithRCode(ctx, directTestHost); err != nil || dirRCode != dnsmessage.RCodeSuccess || dirIP != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("unaffected direct(%s): ip=%v rcode=%v err=%v", directTestHost, dirIP, dirRCode, err)
	}
	sim.upstreamDNS.ClearDomainFaults()

	// 3. Recovery restores direct and exit TCP/UDP with zero loops and zero .tunn leak.
	recDirectIP, recRCode, err := sim.clientStack.QueryDNSAWithRCode(ctx, cnBypassHost)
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
	if got, err := sim.tunEchoTCP(ctx, fakeIP, echoPort, "rec-exit-tcp"); err != nil || got != "exit-a:rec-exit-tcp" {
		t.Fatalf("recovered exit TCP: got=%q err=%v", got, err)
	}
	if got, err := sim.tunEchoUDP(ctx, fakeIP, echoPort, "rec-exit-udp"); err != nil || got != "exit-a:rec-exit-udp" {
		t.Fatalf("recovered exit UDP: got=%q err=%v", got, err)
	}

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

	fakeIP, err := sim.clientStack.QueryDNSA(ctx, publicEchoHost)
	if err != nil || !tun.DefaultFakeIPPrefix.Contains(fakeIP) {
		t.Fatalf("queryDNSA(%s) = %v, err=%v", publicEchoHost, fakeIP, err)
	}
	directIP, err := sim.clientStack.QueryDNSA(ctx, directTestHost)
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
			c, err := sim.clientStack.DialTCP(streamCtx, dstIP, dstPort)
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
		c, err := sim.clientStack.DialUDP(fakeIP, echoPort)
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

	// Wait for at least one chunk on any long-lived stream to exercise each transition.
	waitChunkAdvance := func(label string) {
		before := exitChunks.Load() + directChunks.Load() + udpEchoChunks.Load()
		simutil.WaitUntil(t, 2*time.Second, label, func() bool {
			return exitChunks.Load()+directChunks.Load()+udpEchoChunks.Load() > before
		})
	}

	// Transition 1: Mid-stream policy hot-swap (ModeAll -> ModeBypass -> ModeAll).
	sim.eng.SetRoutePolicy(exitroute.Policy{Mode: exitroute.ModeBypass, Code: 86})
	waitChunkAdvance("stream progress under ModeBypass")
	sim.eng.SetRoutePolicy(exitroute.Policy{Mode: exitroute.ModeAll})
	waitChunkAdvance("stream progress after restore to ModeAll")

	// Transition 2: Mid-stream exit node switch (exit-a -> exit-b).
	sim.withAMPsDisabled(func() {
		if _, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-b", HostKey: sim.exitB.HostKeyLine}); err != nil {
			t.Fatalf("mid-stream Select(exit-b): %v", err)
		}
	})
	waitChunkAdvance("stream progress after Select(exit-b)")

	// Transition 3: Mid-stream roam (Rebind + Reset + ClearDegraded).
	sim.RebindClientSockets()
	sim.client.Reset()
	sim.dialer.ClearDegraded()

	// Verify new streams converge cleanly on exit-b.
	simutil.WaitUntil(t, 6*time.Second, "convergence on exit-b after mid-stream transitions", func() bool {
		cctx, ccancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		defer ccancel()
		newFakeIP, err := sim.clientStack.QueryDNSA(cctx, publicEchoHost)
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

// TestTunSimBypassDNSChaosFaultModes exercises bypass DNS fault modes
// end-to-end through tunSim:
//  1. SERVFAIL/REFUSED failover from primary to IPv6 literal backup upstream
//     while Fake-IP TypeA/TypeAAAA/TypeHTTPS NODATA isolation stays intact;
//  2. Blackholed TCP/53 upstream failing over to healthy IPv6 backup TCP upstream;
//  3. Reflected QR=1 response packets sent to virtual DNS dropped silently.
func TestTunSimBypassDNSChaosFaultModes(t *testing.T) {
	t.Parallel()

	backupV6 := startMockUpstreamDNSV6(t, [4]byte{127, 0, 0, 1})

	opts := defaultTunSimOptions(605)
	primary := startMockUpstreamDNS(t, 605, [4]byte{127, 0, 0, 1}, netip.MustParseAddr("::1").As16())
	opts.upstreamDNS = primary.addr + "," + backupV6.addr

	sim := newTunSim(t, opts)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	sim.withAMPsDisabled(func() {
		if _, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.HostKeyLine}); err != nil {
			t.Fatalf("Select(exit-a): %v", err)
		}
	})

	// Primary SERVFAIL and REFUSED must fail over to IPv6 literal backup upstream.
	for _, tc := range []struct {
		name  string
		fault dnsFaultMode
	}{
		{"SERVFAIL", dnsFaultSERVFAIL},
		{"REFUSED", dnsFaultREFUSED},
	} {
		primary.SetFault(tc.fault)
		ip, rcode, err := sim.clientStack.QueryDNSAWithRCode(ctx, directTestHost)
		if err != nil || rcode != dnsmessage.RCodeSuccess || ip != netip.MustParseAddr("127.0.0.1") {
			t.Fatalf("%s failover: ip=%v rcode=%v err=%v, want 127.0.0.1 NOERROR", tc.name, ip, rcode, err)
		}
		// Fake-IP TypeA + TypeAAAA/TypeHTTPS NODATA remain intact.
		fakeIP, fakeRCode, err := sim.clientStack.QueryDNSAWithRCode(ctx, publicEchoHost)
		if err != nil || fakeRCode != dnsmessage.RCodeSuccess || !tun.DefaultFakeIPPrefix.Contains(fakeIP) {
			t.Fatalf("%s Fake-IP TypeA: ip=%v rcode=%v err=%v", tc.name, fakeIP, fakeRCode, err)
		}
		for _, qtype := range []dnsmessage.Type{dnsmessage.TypeAAAA, dnsmessage.Type(65)} {
			msg, err := sim.clientStack.QueryDNSRaw(ctx, publicEchoHost, qtype)
			if err != nil || msg.RCode != dnsmessage.RCodeSuccess || len(msg.Answers) != 0 {
				t.Fatalf("%s Fake-IP qtype=%d NODATA: rcode=%v answers=%d err=%v", tc.name, qtype, msg.RCode, len(msg.Answers), err)
			}
		}
	}
	primary.SetFault(dnsFaultNone)

	// Reflected QR=1 packet sent to 198.18.0.1:53 must be silently dropped.
	beforeDirectQ := len(primary.Queries()) + len(backupV6.Queries())
	beforeFakeAllocs := sim.eng.Stats().FakeIPAlloc
	for _, dom := range []string{directTestHost, "qr1-exit-chaos.example"} {
		b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
			ID:       0x7171,
			Response: true,
			RCode:    dnsmessage.RCodeSuccess,
		})
		_ = b.StartQuestions()
		_ = b.Question(dnsmessage.Question{
			Name:  dnsmessage.MustNewName(dom + "."),
			Type:  dnsmessage.TypeA,
			Class: dnsmessage.ClassINET,
		})
		rawQR1, err := b.Finish()
		if err != nil {
			t.Fatal(err)
		}
		uconn, err := sim.clientStack.DialUDP(tun.DefaultDNSAddr, 53)
		if err != nil {
			t.Fatalf("DialUDP DNS: %v", err)
		}
		_ = uconn.SetDeadline(time.Now().Add(200 * time.Millisecond))
		if _, err := uconn.Write(rawQR1); err != nil {
			_ = uconn.Close()
			t.Fatalf("Write QR=1: %v", err)
		}
		buf := make([]byte, 512)
		if n, rerr := uconn.Read(buf); rerr == nil && n > 0 {
			_ = uconn.Close()
			t.Fatalf("reflected QR=1 packet for %s received %d-byte reply, want silent drop", dom, n)
		}
		_ = uconn.Close()
	}
	if got := len(primary.Queries()) + len(backupV6.Queries()); got != beforeDirectQ {
		t.Fatalf("QR=1 packet forwarded upstream: before=%d after=%d", beforeDirectQ, got)
	}
	if got := sim.eng.Stats().FakeIPAlloc; got != beforeFakeAllocs {
		t.Fatalf("QR=1 packet allocated Fake-IP: before=%d after=%d", beforeFakeAllocs, got)
	}

	// Blackholed TCP/53 primary must fail over to healthy backup TCP/53 upstream.
	blackholeTCP, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = blackholeTCP.Close() })
	go func() {
		for {
			c, err := blackholeTCP.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				<-ctx.Done()
			}(c)
		}
	}()

	healthyTCP, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = healthyTCP.Close() })
	go func() {
		for {
			c, err := healthyTCP.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var lb [2]byte
				if _, err := io.ReadFull(conn, lb[:]); err != nil {
					return
				}
				n := int(binary.BigEndian.Uint16(lb[:]))
				req := make([]byte, n)
				if _, err := io.ReadFull(conn, req); err != nil {
					return
				}
				var p dnsmessage.Parser
				hdr, err := p.Start(req)
				if err != nil {
					return
				}
				q, err := p.Question()
				if err != nil {
					return
				}
				b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
					ID:                 hdr.ID,
					Response:           true,
					RecursionDesired:   hdr.RecursionDesired,
					RecursionAvailable: true,
					RCode:              dnsmessage.RCodeSuccess,
				})
				_ = b.StartQuestions()
				_ = b.Question(q)
				_ = b.StartAnswers()
				_ = b.AResource(dnsmessage.ResourceHeader{
					Name:  q.Name,
					Type:  dnsmessage.TypeA,
					Class: dnsmessage.ClassINET,
					TTL:   60,
				}, dnsmessage.AResource{A: [4]byte{127, 0, 0, 1}})
				resp, err := b.Finish()
				if err != nil {
					return
				}
				var out [2]byte
				binary.BigEndian.PutUint16(out[:], uint16(len(resp)))
				_, _ = conn.Write(append(out[:], resp...))
			}(c)
		}
	}()

	optsTCP := defaultTunSimOptions(606)
	optsTCP.upstreamDNS = blackholeTCP.Addr().String() + "," + healthyTCP.Addr().String()
	simTCP := newTunSim(t, optsTCP)

	tconn, err := simTCP.clientStack.DialTCP(ctx, tun.DefaultDNSAddr, 53)
	if err != nil {
		t.Fatalf("DialTCP/53: %v", err)
	}
	defer tconn.Close()
	_ = tconn.SetDeadline(time.Now().Add(6 * time.Second))
	qb := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 0x3131, RecursionDesired: true})
	_ = qb.StartQuestions()
	_ = qb.Question(dnsmessage.Question{
		Name:  dnsmessage.MustNewName(directTestHost + "."),
		Type:  dnsmessage.TypeA,
		Class: dnsmessage.ClassINET,
	})
	rawQ, err := qb.Finish()
	if err != nil {
		t.Fatal(err)
	}
	var qlen [2]byte
	binary.BigEndian.PutUint16(qlen[:], uint16(len(rawQ)))
	if _, err := tconn.Write(append(qlen[:], rawQ...)); err != nil {
		t.Fatalf("write TCP DNS query: %v", err)
	}
	var rlen [2]byte
	if _, err := io.ReadFull(tconn, rlen[:]); err != nil {
		t.Fatalf("read TCP DNS len: %v", err)
	}
	rbuf := make([]byte, int(binary.BigEndian.Uint16(rlen[:])))
	if _, err := io.ReadFull(tconn, rbuf); err != nil {
		t.Fatalf("read TCP DNS body: %v", err)
	}
	var tmsg dnsmessage.Message
	if err := tmsg.Unpack(rbuf); err != nil {
		t.Fatalf("Unpack TCP DNS resp: %v", err)
	}
	if tmsg.RCode != dnsmessage.RCodeSuccess || len(tmsg.Answers) != 1 || tmsg.Answers[0].Body.(*dnsmessage.AResource).A != [4]byte{127, 0, 0, 1} {
		t.Fatalf("TCP DNS blackhole failover: rcode=%v answers=%+v, want 127.0.0.1 NOERROR", tmsg.RCode, tmsg.Answers)
	}

	sim.osRouter.AssertNoLoops(t, "bypass-dns-chaos")
	simTCP.osRouter.AssertNoLoops(t, "bypass-dns-tcp-chaos")
	closeSimPromptly(t, simTCP, 5*time.Second)
	closeSimPromptly(t, sim, 5*time.Second)
}

func startMockUpstreamDNSV6(t *testing.T, answerV4 [4]byte) *mockUpstreamDNS {
	t.Helper()
	pc, err := net.ListenPacket("udp6", "[::1]:0")
	if err != nil {
		t.Fatalf("listen mock upstream DNS v6: %v", err)
	}
	m := &mockUpstreamDNS{
		addr:         pc.LocalAddr().String(),
		pc:           pc,
		answerV4:     answerV4,
		answerV6:     netip.MustParseAddr("::1").As16(),
		closed:       make(chan struct{}),
		domainFaults: make(map[string]dnsFaultMode),
		records:      make(map[string][]netip.Addr),
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		buf := make([]byte, 4096)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			var p dnsmessage.Parser
			hdr, err := p.Start(buf[:n])
			if err != nil {
				continue
			}
			q, err := p.Question()
			if err != nil {
				continue
			}
			qname := strings.ToLower(strings.TrimSuffix(q.Name.String(), "."))
			m.mu.Lock()
			m.queries = append(m.queries, qname)
			m.mu.Unlock()
			resp, ok := m.buildResponse(hdr, q, qname, dnsFaultNone, nil)
			if !ok {
				continue
			}
			_, _ = pc.WriteTo(resp, addr)
		}
	}()
	t.Cleanup(func() { m.Close() })
	return m
}
