package listener

import (
	"context"
	"crypto/ed25519"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/stun"
	"tunn.sh/internal/x/testing/natlab"
)

func TestExpandPredictedPorts(t *testing.T) {
	t.Parallel()

	portsOf := func(cands []link.Candidate, host string) []int {
		var out []int
		for _, c := range cands {
			if c.Host == host {
				out = append(out, c.Port)
			}
		}
		return out
	}

	t.Run("positive stride", func(t *testing.T) {
		in := []link.Candidate{
			{Type: "srflx", Host: "203.0.113.10", Port: 40001},
			{Type: link.CandidateSRFLXAlt, Host: "203.0.113.10", Port: 40002},
			{Type: "host", Host: "10.0.0.1", Port: 20001},
		}
		got := expandPredictedPorts(in)
		if len(got) > maxPunchCandidates {
			t.Fatalf("len(got) = %d, exceeds maxPunchCandidates=%d", len(got), maxPunchCandidates)
		}
		// pred = 40002 + (40002 - 40001) = 40003; window [39998..40008].
		ports := portsOf(got, "203.0.113.10")
		for want := 39998; want <= 40008; want++ {
			if !slices.Contains(ports, want) {
				t.Fatalf("predicted ports %v missing %d", ports, want)
			}
		}
		// Predicted center 40003 is emitted right after the (srflx, srflx-alt) pair.
		if got[2].Port != 40003 {
			t.Fatalf("first predicted port = %d, want 40003 (got=%+v)", got[2].Port, got)
		}
		// Host candidate is still preserved.
		if !slices.Contains(portsOf(got, "10.0.0.1"), 20001) {
			t.Fatalf("host candidate dropped: %+v", got)
		}
	})

	t.Run("negative stride", func(t *testing.T) {
		// Reversed dual-STUN ordering: p1=40002, p2=40001 => pred=40000.
		// Window [39995..40005] still covers p3=40003.
		in := []link.Candidate{
			{Type: "srflx", Host: "203.0.113.10", Port: 40002},
			{Type: link.CandidateSRFLXAlt, Host: "203.0.113.10", Port: 40001},
		}
		got := expandPredictedPorts(in)
		ports := portsOf(got, "203.0.113.10")
		for want := 39995; want <= 40005; want++ {
			if !slices.Contains(ports, want) {
				t.Fatalf("negative stride ports %v missing %d", ports, want)
			}
		}
		if got[2].Port != 40000 {
			t.Fatalf("first predicted port = %d, want 40000", got[2].Port)
		}
	})

	t.Run("large negative stride", func(t *testing.T) {
		in := []link.Candidate{
			{Type: "srflx", Host: "203.0.113.10", Port: 40010},
			{Type: link.CandidateSRFLXAlt, Host: "203.0.113.10", Port: 40000},
		}
		got := expandPredictedPorts(in)
		ports := portsOf(got, "203.0.113.10")
		for want := 39985; want <= 39995; want++ {
			if !slices.Contains(ports, want) {
				t.Fatalf("large negative stride ports %v missing %d", ports, want)
			}
		}
	})

	t.Run("clamped at port bounds", func(t *testing.T) {
		low := expandPredictedPorts([]link.Candidate{
			{Type: "srflx", Host: "203.0.113.10", Port: 3},
			{Type: link.CandidateSRFLXAlt, Host: "203.0.113.10", Port: 2},
		})
		for _, c := range low {
			if c.Port < 1 || c.Port > 65535 {
				t.Fatalf("low-bound port out of range: %+v", c)
			}
		}
		if !slices.Contains(portsOf(low, "203.0.113.10"), 1) {
			t.Fatalf("low-bound ports %v missing 1", portsOf(low, "203.0.113.10"))
		}

		high := expandPredictedPorts([]link.Candidate{
			{Type: "srflx", Host: "203.0.113.10", Port: 65533},
			{Type: link.CandidateSRFLXAlt, Host: "203.0.113.10", Port: 65534},
		})
		for _, c := range high {
			if c.Port < 1 || c.Port > 65535 {
				t.Fatalf("high-bound port out of range: %+v", c)
			}
		}
		if !slices.Contains(portsOf(high, "203.0.113.10"), 65535) {
			t.Fatalf("high-bound ports %v missing 65535", portsOf(high, "203.0.113.10"))
		}

		wild := expandPredictedPorts([]link.Candidate{
			{Type: "srflx", Host: "203.0.113.10", Port: 1000},
			{Type: link.CandidateSRFLXAlt, Host: "203.0.113.10", Port: 65000},
		})
		for _, c := range wild {
			if c.Port < 1 || c.Port > 65535 {
				t.Fatalf("wild-stride port out of range: %+v", c)
			}
		}
		if len(wild) != 2 {
			t.Fatalf("wild-stride len = %d, want 2 (no bogus ports emitted): %+v", len(wild), wild)
		}
	})

	t.Run("bounded by maxPunchCandidates", func(t *testing.T) {
		in := []link.Candidate{
			{Type: "srflx", Host: "203.0.113.10", Port: 40000},
			{Type: link.CandidateSRFLXAlt, Host: "203.0.113.10", Port: 40010},
		}
		for i := 1; i <= 14; i++ {
			in = append(in, link.Candidate{Type: "host", Host: "10.0.0.1", Port: 20000 + i})
		}
		got := usableCandidates(in)
		if len(got) != maxPunchCandidates {
			t.Fatalf("len(got) = %d, want %d", len(got), maxPunchCandidates)
		}
		if !slices.Contains(portsOf(got, "203.0.113.10"), 40020) {
			t.Fatalf("predicted port 40020 crowded out by host candidates: %+v", got)
		}
	})

	t.Run("no expansion without valid pair", func(t *testing.T) {
		// Single srflx (cone caller).
		cone := []link.Candidate{{Type: "srflx", Host: "203.0.113.10", Port: 40001}}
		if got := usableCandidates(cone); len(got) != 1 {
			t.Fatalf("cone got %+v, want 1 candidate", got)
		}
		// Different hosts.
		diffHost := []link.Candidate{
			{Type: "srflx", Host: "203.0.113.10", Port: 40001},
			{Type: link.CandidateSRFLXAlt, Host: "203.0.113.11", Port: 40002},
		}
		if got := usableCandidates(diffHost); len(got) != 2 {
			t.Fatalf("different hosts got %+v, want 2 candidates", got)
		}
		// Same port.
		samePort := []link.Candidate{
			{Type: "srflx", Host: "203.0.113.10", Port: 40001},
			{Type: link.CandidateSRFLXAlt, Host: "203.0.113.10", Port: 40001},
		}
		if got := usableCandidates(samePort); len(got) != 2 {
			t.Fatalf("same port got %+v, want 2 candidates", got)
		}
	})
}

// TestServePunchSymmetricCallerStrideNatlab drives the real node servePunch →
// usableCandidates → startSpray path on a Port-Restricted Cone natlab endpoint
// against a Symmetric caller endpoint. The caller learns (p1, p2) via dual
// STUN and sends ("srflx", "srflx-alt") in PunchReq.Candidates; the node's
// predicted-window spray opens its cone pinhole for the caller's actual p3
// mapping toward the node so a real tunn-direct/3 QUIC handshake succeeds.
func TestServePunchSymmetricCallerStrideNatlab(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		w := natlab.New(7)
		primary := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 10}))
		secondary := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 11}))

		callerEP := w.Add("caller", natlab.Symmetric)
		nodeEP := w.Add("node", natlab.Cone)
		defer callerEP.Close()
		defer nodeEP.Close()

		// Bind a real Listener directly onto the cone natlab endpoint so
		// HandlePunch runs the real usableCandidates + startSpray path.
		priv := hostKey(t)
		dl := newNatlabDirectLink(t, ctx, priv, nodeEP)

		// Caller runs real dual-STUN on its symmetric endpoint to obtain (p1, p2).
		legs := []stun.Leg{
			{Server: primary.String(), Addr: net.UDPAddrFromAddrPort(primary)},
			{Server: secondary.String(), Addr: net.UDPAddrFromAddrPort(secondary)},
		}
		res, err := stun.DetectNATDual(ctx, callerEP, legs, nil, 0)
		if err != nil {
			t.Fatalf("DetectNATDual: %v", err)
		}
		if res.V4.Class != stun.NATSymmetric || !res.V4.Mapped.IsValid() || !res.V4.Mapped2.IsValid() {
			t.Fatalf("unexpected STUN result: %+v", res.V4)
		}

		const tok = "sym-stride-token"
		resp := dl.HandlePunch(ctx, link.PunchReq{
			Token: tok,
			Candidates: []link.Candidate{
				{Type: "srflx", Host: res.V4.Mapped.Addr().String(), Port: int(res.V4.Mapped.Port())},
				{Type: "srflx-alt", Host: res.V4.Mapped2.Addr().String(), Port: int(res.V4.Mapped2.Port())},
			},
		})
		if !resp.OK {
			t.Fatalf("servePunch refused: %+v", resp)
		}

		// Give the node's initial spray burst a moment to open its cone pinhole
		// for the predicted port window, then dial the node's public cone address
		// from callerEP (which allocates p3 on the symmetric NAT).
		time.Sleep(50 * time.Millisecond)

		callerTr := &quic.Transport{Conn: callerEP}
		t.Cleanup(func() { _ = callerTr.Close() })

		dialCtx, dialCancel := context.WithTimeout(ctx, 2*time.Second)
		defer dialCancel()
		qconn, err := callerTr.Dial(dialCtx, net.UDPAddrFromAddrPort(nodeEP.PublicAddr()),
			directClientTLS3(priv.Public().(ed25519.PublicKey), tok, 0, nil), &quic.Config{})
		if err != nil {
			t.Fatalf("QUIC dial from symmetric caller to cone node failed (cone pinhole not opened for predicted port): %v", err)
		}
		_ = qconn.CloseWithError(0, "done")
	})
}

// TestSplitExitRetainsSrflxAndSymmetricDropsIt drives the real dual-STUN
// classifier over natlab and feeds its verdict into srflxCandidate (the exact
// call refreshStun makes): a split-tunnel exit classifies NATSplitExit and
// retains the primary srflx, while a real same-IP symmetric NAT classifies
// NATSymmetric and drops the srflx.
func TestSplitExitRetainsSrflxAndSymmetricDropsIt(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	t.Run("split-exit retains srflx", func(t *testing.T) {
		w := natlab.New(1)
		primary := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 10}))
		secondary := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 11}))
		ep := w.AddSplit("split-node", natlab.Cone)
		defer ep.Close()
		ep.ProxyRoute(secondary)

		legs := []stun.Leg{
			{Server: primary.String(), Addr: net.UDPAddrFromAddrPort(primary)},
			{Server: secondary.String(), Addr: net.UDPAddrFromAddrPort(secondary)},
		}
		res, err := stun.DetectNATDual(ctx, ep, legs, nil, 0)
		if err != nil {
			t.Fatalf("DetectNATDual: %v", err)
		}
		if res.V4.Class != stun.NATSplitExit {
			t.Fatalf("V4.Class = %q, want %q", res.V4.Class, stun.NATSplitExit)
		}
		cand := srflxCandidate(res.V4.Mapped, res.V4.Class == stun.NATSymmetric)
		if cand == nil {
			t.Fatalf("srflxCandidate returned nil for split-exit (mapped=%v)", res.V4.Mapped)
		}
		want := ep.PublicAddr()
		if cand.Type != "srflx" || cand.Host != want.Addr().String() || cand.Port != int(want.Port()) {
			t.Fatalf("srflxCandidate = %+v, want srflx %v", cand, want)
		}
	})

	t.Run("real symmetric drops srflx", func(t *testing.T) {
		w := natlab.New(1)
		primary := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 10}))
		secondary := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 11}))
		ep := w.Add("sym-node", natlab.Symmetric)
		defer ep.Close()

		legs := []stun.Leg{
			{Server: primary.String(), Addr: net.UDPAddrFromAddrPort(primary)},
			{Server: secondary.String(), Addr: net.UDPAddrFromAddrPort(secondary)},
		}
		res, err := stun.DetectNATDual(ctx, ep, legs, nil, 0)
		if err != nil {
			t.Fatalf("DetectNATDual: %v", err)
		}
		if res.V4.Class != stun.NATSymmetric {
			t.Fatalf("V4.Class = %q, want %q", res.V4.Class, stun.NATSymmetric)
		}
		if cand := srflxCandidate(res.V4.Mapped, res.V4.Class == stun.NATSymmetric); cand != nil {
			t.Fatalf("srflxCandidate = %+v, want nil for symmetric NAT", cand)
		}
	})
}

// TestHandleProbeLearnsPrflxAndReachesBack verifies that a valid-token punch
// probe causes the node to learn the observed source address as a prflx
// candidate (at most once per token), answer with a pong, and spray back to
// that observed address — while ignoring invalid tokens and oversized probes.
func TestHandleProbeLearnsPrflxAndReachesBack(t *testing.T) {
	t.Parallel()
	dl := startListener(t, hostKey(t), StunConfig{Primary: "off"})
	nodeAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}

	// Caller punches with no advertised candidates (or stale/proxy ones); its
	// real UDP socket is only revealed when its punch ping reaches the node.
	resp := dl.HandlePunch(t.Context(), link.PunchReq{Token: "prflx-1"})
	if !resp.OK {
		t.Fatalf("punch refused: %+v", resp)
	}

	caller, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer caller.Close()
	cport := caller.LocalAddr().(*net.UDPAddr).Port

	pingPkt := link.EncodePunchProbe(link.PunchKindPing, "prflx-1")

	// Caller must receive both the immediate pong and at least one spray ping
	// reaching back to its observed socket address. The probe is re-sent on a
	// short cadence inside a wall-clock budget: the node's UDP read loop can
	// start (or be scheduled) slightly after the first datagram, so a single
	// probe is not reliable. Each valid ping re-answers the pong; the prflx is
	// learned once per token, which is what the assertions below pin.
	var sawPong, sawPing bool
	buf := make([]byte, 1024)
	deadline := time.Now().Add(10 * time.Second)
	for !(sawPong && sawPing) {
		if !time.Now().Before(deadline) {
			t.Fatalf("waiting for pong+ping on observed addr (sawPong=%v sawPing=%v)", sawPong, sawPing)
		}
		if _, err := caller.WriteToUDP(pingPkt, nodeAddr); err != nil {
			t.Fatal(err)
		}
		_ = caller.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		n, _, err := caller.ReadFromUDP(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			t.Fatalf("waiting for pong+ping on observed addr (sawPong=%v sawPing=%v): %v", sawPong, sawPing, err)
		}
		if !link.IsPunchProbe(buf[:n]) || link.PunchToken(buf[:n]) != "prflx-1" {
			continue
		}
		switch link.PunchKind(buf[:n]) {
		case link.PunchKindPong:
			sawPong = true
		case link.PunchKindPing:
			sawPing = true
		}
	}

	readPrflx := func(tok string) (link.Candidate, bool) {
		return dl.punch.getPrflx(tok)
	}

	got, ok := readPrflx("prflx-1")
	if !ok {
		t.Fatal("prflx candidate was not learned from valid-token probe")
	}
	if got.Type != "prflx" || got.Host != "127.0.0.1" || got.Port != cport {
		t.Fatalf("prflx = %+v, want prflx 127.0.0.1:%d", got, cport)
	}

	// A second probe for the same token from a different socket must NOT
	// overwrite the learned prflx (added at most once per token), and must stop
	// the prflx spray cleanly.
	other, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.WriteToUDP(link.EncodePunchProbe(link.PunchKindPing, "prflx-1"), nodeAddr); err != nil {
		t.Fatal(err)
	}
	eventually(t, time.Second, "spray for token prflx-1 to deregister", func() bool {
		return !sprayRegistered(dl, "prflx-1")
	})
	got2, _ := readPrflx("prflx-1")
	if got2 != got {
		t.Fatalf("second probe overwrote prflx: got %+v, want %+v", got2, got)
	}

	// Invalid token and oversized probe must not learn prflx or draw a reply.
	stranger, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer stranger.Close()
	if _, err := stranger.WriteToUDP(link.EncodePunchProbe(link.PunchKindPing, "unknown-tok"), nodeAddr); err != nil {
		t.Fatal(err)
	}
	oversized := link.EncodePunchProbe(link.PunchKindPing, strings.Repeat("a", punchTokenMax+8))
	if _, err := stranger.WriteToUDP(oversized, nodeAddr); err != nil {
		t.Fatal(err)
	}
	_ = stranger.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if n, _, err := stranger.ReadFromUDP(buf); err == nil {
		t.Fatalf("stranger received unexpected %d-byte reply", n)
	}
	if _, ok := readPrflx("unknown-tok"); ok {
		t.Fatal("invalid token learned a prflx candidate")
	}
}

// TestLearnPrflxBounded pins the memory bound on punchPrflx: even when more
// than punchTokenMax distinct live tokens send probes, the table stays capped
// at punchTokenMax.
func TestLearnPrflxBounded(t *testing.T) {
	t.Parallel()
	dl := &Listener{
		tokens: newTokenTable(time.Minute, punchTokenMax*2),
	}

	for i := 0; i < punchTokenMax+20; i++ {
		tok := "t-" + strconv.Itoa(i)
		dl.tokens.add(tok)
		addr := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 1), Port: 30000 + i}
		dl.learnPrflx(tok, addr)
	}
	n := dl.punch.prflxLen()
	if n > punchTokenMax {
		t.Fatalf("len(punchPrflx) = %d, want <= %d", n, punchTokenMax)
	}
}
