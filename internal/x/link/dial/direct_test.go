package dial

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/linktest"
	"tunn.sh/internal/x/stun"
)

// ── restricted-cone NAT simulator ───────────────────────────────────────────

// filteredConn is a UDP socket that drops inbound datagrams from a source the
// local app has not sent to — the restricted-cone NAT rule. Translation is
// identity (the app's own socket is the "external" address), which is all a
// same-host simulation needs: the pinhole semantics are what matter.
type filteredConn struct {
	u *net.UDPConn

	mu      sync.Mutex
	allowed map[string]bool
}

func newFiltered(t *testing.T) *filteredConn {
	t.Helper()
	u, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	f := &filteredConn{u: u, allowed: map[string]bool{}}
	t.Cleanup(func() { _ = u.Close() })
	return f
}

func (f *filteredConn) port() int { return f.u.LocalAddr().(*net.UDPAddr).Port }

func (f *filteredConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	f.mu.Lock()
	f.allowed[addr.String()] = true
	f.mu.Unlock()
	return f.u.WriteTo(p, addr)
}

// ReadFrom drops any datagram whose source the app has not sent to, looping
// until one is admitted or the deadline fires.
func (f *filteredConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		n, addr, err := f.u.ReadFrom(p)
		if err != nil {
			return 0, nil, err
		}
		f.mu.Lock()
		ok := f.allowed[addr.String()]
		f.mu.Unlock()
		if ok {
			return n, addr, nil
		}
	}
}

func (f *filteredConn) Close() error                       { return f.u.Close() }
func (f *filteredConn) LocalAddr() net.Addr                { return f.u.LocalAddr() }
func (f *filteredConn) SetDeadline(t time.Time) error      { return f.u.SetDeadline(t) }
func (f *filteredConn) SetReadDeadline(t time.Time) error  { return f.u.SetReadDeadline(t) }
func (f *filteredConn) SetWriteDeadline(t time.Time) error { return f.u.SetWriteDeadline(t) }

// ── scenarios ───────────────────────────────────────────────────────────────

// TestWANPunchThroughRestrictedConeNAT drives the caller's WAN stage against a
// node behind a second restricted-cone NAT sim: the caller's spray opens its own
// pinhole toward the node, the node's spray opens its pinhole toward the caller,
// and the QUIC direct link completes end to end with bytes echoed back.
func TestWANPunchThroughRestrictedConeNAT(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)

	callerPC := newFiltered(t)
	nodePC := newFiltered(t)
	// The node learns the caller's candidate over punch signalling (exercised
	// elsewhere); here the harness hands it over directly.
	callerCandidate := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: callerPC.port()}
	node := startSim(t, key, "", nodePC, []*net.UDPAddr{callerCandidate}, echoBackend)

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := runDialSplice(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		HeadStart: 50 * time.Millisecond, WanWindow: 3 * time.Second,
		Log:       io.Discard,
		newSocket: func() (net.PacketConn, error) { return callerPC, nil },
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				wan:     true,
				hostPub: pub,
				cands:   []link.Candidate{{Type: "srflx", Host: "127.0.0.1", Port: node.Port}},
			}, nil
		},
		startRelayFn: func(context.Context, chan<- *winner) {},
	}, strings.NewReader("wan\n"), &out)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.String() != "wan\n" {
		t.Fatalf("WAN echo = %q, want %q", out.String(), "wan\n")
	}
}

// TestHostKeyPinRejectsImpostor proves the caller never completes a QUIC link to
// a node whose certificate does not match the host key learned over the relay:
// the direct leg is rejected and the relay fallback is used.
func TestHostKeyPinRejectsImpostor(t *testing.T) {
	t.Parallel()
	node := startTestNode(t, testHostKey(t), "", echoBackend)
	impostorKey := testHostKey(t) // a key the node does NOT have
	resp := punchRespJSON(authKeyLine(t, impostorKey), "host", "127.0.0.1", node.Port)
	tr := newFakeRelayTransport(resp, true)

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := runDialSplice(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		StunPrimary:    "off",
		Log:            io.Discard,
		HeadStart:      50 * time.Millisecond,
		RelayTransport: tr,
	}, strings.NewReader("hi\n"), &out)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(out.String(), "SSH-2.0-fake") {
		t.Fatalf("expected the relay fallback, got %q", out.String())
	}
	if tr.relayDialed.Load() == 0 {
		t.Errorf("the relay fallback did not run")
	}
}

// ── symmetric-NAT detection (STUN) ──────────────────────────────────────────

// TestGatherStunSymmetric: two STUN servers reporting different ports on the
// same IP (a per-destination NAT) yields symmetric=true and advertises both
// mappings ("srflx" + "srflx-alt") via callerCandidates for port-stride
// prediction; agreeing servers yield a single srflx with no alt.
func TestGatherStunSymmetric(t *testing.T) {
	t.Parallel()
	a := startLyingStun(t)
	b := startLyingStun(t)

	r := newStunRunner(t, a.String(), b.String())
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	srflx, symmetric := r.gatherStun(ctx)
	if !symmetric {
		t.Fatalf("expected symmetric NAT, got srflx=%+v symmetric=%v", srflx, symmetric)
	}
	if srflx == nil || srflx.Type != "srflx" {
		t.Fatalf("expected primary srflx candidate for symmetric stride pair, got %+v", srflx)
	}
	var sawAlt bool
	for _, c := range r.callerCandidates(srflx, nil) {
		if c.Type == link.CandidateSRFLXAlt && c.Host == srflx.Host && c.Port != srflx.Port {
			sawAlt = true
		}
	}
	if !sawAlt {
		t.Fatalf("expected %q companion in callerCandidates(%+v), got %+v",
			link.CandidateSRFLXAlt, srflx, r.callerCandidates(srflx, nil))
	}

	// The same server twice: non-symmetric, with a single srflx and no alt.
	r2 := newStunRunner(t, a.String(), a.String())
	ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	srflx2, symmetric2 := r2.gatherStun(ctx2)
	if symmetric2 {
		t.Fatal("one server cannot be symmetric")
	}
	if srflx2 == nil || srflx2.Type != "srflx" {
		t.Fatalf("expected a srflx candidate, got %+v", srflx2)
	}
	for _, c := range r2.callerCandidates(srflx2, nil) {
		if c.Type == link.CandidateSRFLXAlt {
			t.Fatalf("non-symmetric NAT unexpectedly advertised %+v", c)
		}
	}
}

// newStunRunner builds a runner with a bound UDP socket handed to a
// quic.Transport and the non-QUIC reader running, so gatherStun can STUN against
// the given servers.
func newStunRunner(t *testing.T, primary, secondary string) *runner {
	t.Helper()
	// Keep this real-STUN test off the user's NAT cache without mutating env:
	// an isolated temp path ensures gatherStun never touches or reads
	// $XDG_CACHE_HOME/tunn.sh/nat.json.
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	r := &runner{cfg: Config{
		StunPrimary:   primary,
		StunSecondary: secondary,
		Cache:         newMemCacheStore(),
	}}
	r.pc = pc
	r.tr = &quic.Transport{Conn: pc}
	r.stunCh = make(chan stun.Datagram, 32)
	r.stunPC = stun.NewChanConn(r.tr.WriteTo, r.tr.Conn.LocalAddr, r.stunCh, closed)
	go r.readNonQUIC(ctx, r.tr, r.stunCh, nil, nil, &r.waiter)
	t.Cleanup(func() {
		cancel()
		close(closed)
		_ = r.tr.Close()
		_ = pc.Close()
	})
	return r
}

// startLyingStun starts a STUN endpoint on an ephemeral 127.0.0.1 port that
// reports every request's source as that same 127.0.0.1:port (a fixed forged
// mapping), so two of them disagree and simulate a symmetric NAT.
func startLyingStun(t *testing.T) *net.UDPAddr {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	port := pc.LocalAddr().(*net.UDPAddr).Port
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			msg, err := stun.Decode(buf[:n])
			if err != nil || msg.Type != stun.BindingRequest {
				continue
			}
			mapped := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(port))
			_, _ = pc.WriteToUDP(stun.EncodeBindingResponse(msg.TransactionID, mapped), from)
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr)
}

// ── local peer cache (early WAN dial) ────────────────────────────────────────

// runnerWakeTransport answers the punch like a real node: on PunchReq it sprays a
// direct PunchPing at the caller's candidates from the node's own socket, then
// (after respDelay) returns the PunchResp. DialRelay and Relay fail, so a test
// proves the session landed on the direct path, not the relay.
type runnerWakeTransport struct {
	*stubRelayTransport
	hostKey   string
	cands     []link.Candidate
	nodeTr    *quic.Transport
	wakeDelay time.Duration
	respDelay time.Duration
	// respGate, when non-nil, blocks PunchResp until closed (or respGateTimeout
	// elapses). Tests that assert an early punch beat PunchResp leave it open
	// until after Run returns and respReturned is checked, so a passing run
	// never depends on wall-clock timing while a regressed one times out and
	// sets respReturned.
	respGate        <-chan struct{}
	respGateTimeout time.Duration
	// wake, when set, yields extra addresses the synthetic PunchPing is sprayed
	// at, in addition to req.Candidates. The caller's own host candidates are
	// real interfaces (netiface.List omits loopback), which a loopback node sim
	// cannot reach, so a test that needs the direct PunchPing to arrive on a
	// srflx-less caller supplies its socket address here.
	wake         func() []*net.UDPAddr
	respReturned atomic.Bool
}

func newRunnerWakeTransport(tr *runnerWakeTransport) *runnerWakeTransport {
	tr.stubRelayTransport = &stubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			return &linktest.PunchFunc{
				ExchangeFn: func(req link.PunchReq) (link.PunchResp, error) {
					if tr.wakeDelay > 0 {
						timer := time.NewTimer(tr.wakeDelay)
						defer timer.Stop()
						<-timer.C
					}
					pkt := link.EncodePunchProbe(link.PunchKindPing, req.Token)
					for _, c := range req.Candidates {
						if a, err := net.ResolveUDPAddr("udp", net.JoinHostPort(c.Host, fmt.Sprint(c.Port))); err == nil {
							_, _ = tr.nodeTr.WriteTo(pkt, a)
						}
					}
					if tr.wake != nil {
						for _, a := range tr.wake() {
							_, _ = tr.nodeTr.WriteTo(pkt, a)
						}
					}
					if tr.respGate != nil {
						timeout := tr.respGateTimeout
						if timeout <= 0 {
							timeout = 5 * time.Second
						}
						timer := time.NewTimer(timeout)
						defer timer.Stop()
						select {
						case <-tr.respGate:
						case <-timer.C:
						}
					} else if tr.respDelay > 0 {
						timer := time.NewTimer(tr.respDelay)
						defer timer.Stop()
						<-timer.C
					}
					tr.respReturned.Store(true)
					return link.PunchResp{OK: true, HostKey: tr.hostKey, Candidates: tr.cands}, nil
				},
			}, nil
		},
		DialRelayFn: func(context.Context) (duplex, error) { return nil, errors.New("no relay") },
		RelayFn: func(context.Context, link.RelayReq) (link.RelayResp, error) {
			return link.RelayResp{}, errors.New("no relay")
		},
	}
	return tr
}

// dialConfigFor builds a Config that drives a real tunnel Run against a node sim
// over the given transport and a counting STUN server (so the caller has a
// non-symmetric srflx and WAN punching is eligible).
func dialConfigFor(t *testing.T, tr link.RelayTransport, stunAddr string, cache link.CacheStore) Config {
	t.Helper()
	return Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		StunPrimary: stunAddr, StunSecondary: "off",
		Cache:           cache,
		DisableNATCache: true,
		Log:             io.Discard,
		HeadStart:       50 * time.Millisecond, WanWindow: 3 * time.Second,
		RelayTransport: tr,
		newSocket: func() (net.PacketConn, error) {
			return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		},
		startRelayFn: func(context.Context, chan<- *winner) {},
	}
}

// TestDialStalePeerCacheFallsBackToPunchResp proves a stale peer-cache entry
// degrades cleanly to the fresh PunchResp: with a cached srflx that cannot be
// dialed, or a cached host key the node does not present, the session still comes
// up over the fresh candidates with no failure.
func TestDialStalePeerCacheFallsBackToPunchResp(t *testing.T) {
	cases := []struct {
		name  string
		entry func(node *testNode, impostor string) peerCacheEntry
	}{
		{
			name: "wrong port",
			entry: func(node *testNode, _ string) peerCacheEntry {
				return peerCacheEntry{
					Candidates: []link.Candidate{{Type: "srflx", Host: "192.0.2.9", Port: 9}},
					HostKey:    node.HostKeyLine,
				}
			},
		},
		{
			name: "rotated host key",
			entry: func(node *testNode, impostor string) peerCacheEntry {
				return peerCacheEntry{
					Candidates: []link.Candidate{{Type: "srflx", Host: "127.0.0.1", Port: node.Port}},
					HostKey:    impostor,
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			key := testHostKey(t)
			node := startTestNode(t, key, "", echoBackend)
			stunSrv := startCountingStun(t, 0)
			tr := newRunnerWakeTransport(&runnerWakeTransport{
				hostKey: node.HostKeyLine,
				cands: []link.Candidate{
					{Type: "host", Host: "127.0.0.1", Port: node.Port},
					{Type: "srflx", Host: "127.0.0.1", Port: node.Port},
				},
				nodeTr: node.Sim.Tr,
			})
			cache := newMemCacheStore()
			seedPeerCache(t, cache, "relay", "gpu.tunn", tc.entry(node, authKeyLine(t, testHostKey(t))))

			var out strings.Builder
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := runDialSplice(ctx, dialConfigFor(t, tr, stunSrv.addr.String(), cache), strings.NewReader("stale\n"), &out); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if out.String() != "stale\n" {
				t.Fatalf("echo = %q; want %q (the fresh PunchResp candidate)", out.String(), "stale\n")
			}
		})
	}
}

// TestDialPeerCacheEarlyPunchPingBeatsDelayedPunchResp proves the runner's early
// wake: with the relay's PunchResp delayed 400ms, a warm peer cache lets the dial
// land on the node's direct PunchPing well before the relay answers.
func TestDialPeerCacheEarlyPunchPingBeatsDelayedPunchResp(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)
	stunSrv := startCountingStun(t, 0)
	tr := newRunnerWakeTransport(&runnerWakeTransport{
		hostKey: node.HostKeyLine,
		cands: []link.Candidate{
			{Type: "host", Host: "127.0.0.1", Port: node.Port},
			{Type: "srflx", Host: "127.0.0.1", Port: node.Port},
		},
		nodeTr:    node.Sim.Tr,
		respDelay: 1500 * time.Millisecond,
	})
	cache := newMemCacheStore()
	seedPeerCache(t, cache, "relay", "gpu.tunn", peerCacheEntry{
		Candidates: []link.Candidate{{Type: "srflx", Host: "127.0.0.1", Port: node.Port}},
		HostKey:    node.HostKeyLine,
	})

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := runDialSplice(ctx, dialConfigFor(t, tr, stunSrv.addr.String(), cache), strings.NewReader("early\n"), &out); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.String() != "early\n" {
		t.Fatalf("echo = %q; want %q", out.String(), "early\n")
	}
	if tr.respReturned.Load() {
		t.Fatal("Exchange already returned PunchResp before Run finished; the peer-cache PunchPing wakeup should beat the delayed PunchResp")
	}
}
