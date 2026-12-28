package listener

import (
	"net"
	"testing"
	"time"
	"tunn.sh/internal/x/link"
)

const (
	relayBindAnchorWait = 15 * time.Second
	relayCancelWait     = 5 * time.Second
)

// A winning Geneve bind cancels losing candidates promptly: a blackholed
// candidate does not stall bindRelay until BindLifetimeMs once a live relay
// candidate answers BindAck.
func TestBindRelayCancelsStalledLoserOnWin(t *testing.T) {
	t.Parallel()
	dlR := startListener(t, hostKey(t), StunConfig{Primary: "off"})
	dlB := startListener(t, hostKey(t), StunConfig{Primary: "off"})

	const vni = uint32(0x556677)
	slot, ok := dlR.relays.install(vni, "cancelA", "cancelB", nil, nil, 0, 0)
	if !ok {
		t.Fatal("install relay slot")
	}

	// Blackhole UDP port: never responds to BindReq.
	bh, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bh.Close() })

	ctrl := link.RelayControl{
		Role:           "target",
		VNI:            vni,
		Token:          "cancelB",
		PunchToken:     "cancelPunch",
		BindLifetimeMs: 15000,
		RelayCands: []link.Candidate{
			{Type: "host", Host: "127.0.0.1", Port: bh.LocalAddr().(*net.UDPAddr).Port},
			{Type: "host", Host: "127.0.0.1", Port: dlR.port},
		},
	}

	done := make(chan struct{})
	go func() {
		dlB.bindRelay(ctrl)
		close(done)
	}()

	// Event anchor: wait until the live candidate has actually bound on dlR
	// (or bindRelay has already returned after binding) before starting the
	// promptness budget for cancelling the blackholed loser.
	anchorDeadline := time.Now().Add(relayBindAnchorWait)
	var boundAt time.Time
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
waitAnchor:
	for {
		select {
		case <-done:
			slot.mu.RLock()
			bound := slot.boundB
			slot.mu.RUnlock()
			if !bound {
				t.Fatal("bindRelay returned before live candidate bound")
			}
			break waitAnchor
		case <-ticker.C:
			slot.mu.RLock()
			bound := slot.boundB
			slot.mu.RUnlock()
			if bound {
				boundAt = time.Now()
				break waitAnchor
			}
			if time.Now().After(anchorDeadline) {
				t.Fatal("live candidate never bound on relay slot")
			}
		}
	}

	select {
	case <-done:
		if !boundAt.IsZero() && time.Since(boundAt) > relayCancelWait {
			t.Fatalf("bindRelay took %v after live candidate bound (limit %v)", time.Since(boundAt), relayCancelWait)
		}
	case <-time.After(relayCancelWait):
		t.Fatal("bindRelay did not return promptly after live candidate bound")
	}
}

// Mutation guard: with no live candidate (both candidates blackholed),
// bindRelay must wait out BindLifetimeMs rather than returning early on the
// cancellation path.
func TestBindRelayWaitsLifetimeWithoutLiveWinner(t *testing.T) {
	t.Parallel()
	dlB := startListener(t, hostKey(t), StunConfig{Primary: "off"})

	bh1, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bh1.Close() })

	bh2, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bh2.Close() })

	const lifetime = 1500 * time.Millisecond
	ctrl := link.RelayControl{
		Role:           "target",
		VNI:            0x667788,
		Token:          "noWinTok",
		PunchToken:     "noWinPunch",
		BindLifetimeMs: int(lifetime.Milliseconds()),
		RelayCands: []link.Candidate{
			{Type: "host", Host: "127.0.0.1", Port: bh1.LocalAddr().(*net.UDPAddr).Port},
			{Type: "host", Host: "127.0.0.1", Port: bh2.LocalAddr().(*net.UDPAddr).Port},
		},
	}

	start := time.Now()
	done := make(chan struct{})
	go func() {
		dlB.bindRelay(ctrl)
		close(done)
	}()

	// Wait for at least one probe on bh1 so bindRelay is actively in-flight.
	_ = bh1.SetReadDeadline(time.Now().Add(5 * time.Second))
	var probeBuf [256]byte
	if _, _, err := bh1.ReadFrom(probeBuf[:]); err != nil {
		t.Fatalf("blackhole never received bind probe: %v", err)
	}

	select {
	case <-done:
		if elapsed := time.Since(start); elapsed < lifetime-50*time.Millisecond {
			t.Fatalf("bindRelay returned before BindLifetimeMs (%v < %v)", elapsed, lifetime)
		}
	case <-time.After(relayCancelWait):
		t.Fatalf("bindRelay did not return after BindLifetimeMs (%v)", lifetime)
	}
}

// Closing the direct link aborts an in-flight bindRelay promptly instead of
// leaving it blocked until BindLifetimeMs.
func TestBindRelayShutdownAbortsInFlight(t *testing.T) {
	t.Parallel()
	dlB := startListener(t, hostKey(t), StunConfig{Primary: "off"})

	bh, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bh.Close() })

	ctrl := link.RelayControl{
		Role:           "target",
		VNI:            0x778899,
		Token:          "shutTok",
		PunchToken:     "shutPunch",
		BindLifetimeMs: 15000,
		RelayCands:     []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: bh.LocalAddr().(*net.UDPAddr).Port}},
	}
	done := make(chan struct{})
	go func() {
		dlB.bindRelay(ctrl)
		close(done)
	}()

	// Wait until the first bind probe actually lands on bh, proving bindRelay is
	// actively in-flight before closing dlB.
	_ = bh.SetReadDeadline(time.Now().Add(2 * time.Second))
	var probeBuf [256]byte
	if _, _, err := bh.ReadFrom(probeBuf[:]); err != nil {
		t.Fatalf("blackhole never received bind probe: %v", err)
	}
	_ = dlB.Close()
	select {
	case <-done:
	case <-time.After(relayCancelWait):
		t.Fatal("bindRelay did not abort on shutdown promptly")
	}
}

// TestBindRelayCtxMultiCandidateDoesNotSelfUnbind proves that when multiple
// relay candidates in bindRelayCtx reach the same relay VNI (e.g. LAN + WAN
// hairpin), the second candidate completing Bind does NOT send GeneveUnbind
// and destroy the winning VNI slot.
func TestBindRelayCtxMultiCandidateDoesNotSelfUnbind(t *testing.T) {
	t.Parallel()
	dlB := startListener(t, hostKey(t), StunConfig{Primary: "off"})

	const vni = uint32(0x667788)
	const bindTok = "target-multi-cand"

	unbinds := make(chan string, 8)
	var fixedNonce [link.GeneveNonceLen]byte
	copy(fixedNonce[:], []byte("fedcba9876543210"))

	startFakeRelay := func() int {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pc.Close() })
		go func() {
			buf := make([]byte, 2048)
			for {
				n, from, err := pc.ReadFromUDP(buf)
				if err != nil {
					return
				}
				proto, pktVNI, ok := link.ParseGeneveHeader(buf[:n])
				if !ok || proto != link.GeneveProtoControl || pktVNI != vni {
					continue
				}
				payload := buf[link.GeneveHeaderLen:n]
				if len(payload) == 0 {
					continue
				}
				switch payload[0] {
				case link.GeneveBindReq:
					if chal := link.EncodeGeneveBindChallenge(vni, fixedNonce); chal != nil {
						_, _ = pc.WriteToUDP(chal, from)
					}
				case link.GeneveBindAnswer:
					if ack := link.EncodeGeneveBindAck(vni); ack != nil {
						_, _ = pc.WriteToUDP(ack, from)
					}
				case link.GeneveUnbind:
					if tok, ok := link.DecodeGeneveUnbind(payload); ok {
						select {
						case unbinds <- tok:
						default:
						}
					}
				}
			}
		}()
		return pc.LocalAddr().(*net.UDPAddr).Port
	}

	port1 := startFakeRelay()
	port2 := startFakeRelay()

	dlB.bindRelay(link.RelayControl{
		Role:           "target",
		VNI:            vni,
		Token:          bindTok,
		PunchToken:     "target-punch",
		BindLifetimeMs: 5000,
		RelayCands: []link.Candidate{
			{Type: "host", Host: "127.0.0.1", Port: port1},
			{Type: "host", Host: "127.0.0.1", Port: port2},
		},
	})

	select {
	case tok := <-unbinds:
		t.Fatalf("bindRelayCtx emitted unexpected GeneveUnbind(%q) for sibling candidate", tok)
	case <-time.After(150 * time.Millisecond):
	}
}
