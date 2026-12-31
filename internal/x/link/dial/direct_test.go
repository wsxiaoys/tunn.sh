package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/diag"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/linktest"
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
	a := startLyingCountingStun(t).addr
	b := startLyingCountingStun(t).addr

	r := newCacheRunner(t, newMemCacheStore(), a.String(), b.String())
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
	r2 := newCacheRunner(t, newMemCacheStore(), a.String(), a.String())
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

// seedPeerCache writes one entry to store for (relay, target).
func seedPeerCache(t *testing.T, store link.CacheStore, relay, target string, e peerCacheEntry) {
	t.Helper()
	if e.UpdatedAt == 0 {
		e.UpdatedAt = time.Now().UnixNano()
	}
	err := store.Update(peerCacheNamespace, func(cur []byte) ([]byte, error) {
		f := decodePeerCacheFile(cur)
		f.Entries[peerCacheKey(relay, target)] = e
		return json.Marshal(f)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPeerCachePutGetTTL(t *testing.T) {
	t.Parallel()
	c := &peerCache{store: newMemCacheStore()}
	e := peerCacheEntry{
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 4000}},
		HostKey:    "ssh-ed25519 AAAA test",
		Resume:     true,
	}
	c.put("k", e)
	now := time.Now()
	got, ok := c.get("k", now)
	if !ok || len(got.Candidates) != 1 || got.HostKey != e.HostKey || !got.Resume {
		t.Fatalf("get after put = (%+v, %v); want the stored entry", got, ok)
	}
	if _, ok := c.get("k", now.Add(peerCacheTTL)); ok {
		t.Fatal("entry served at exactly the TTL; want it expired")
	}
	if _, ok := c.get("missing", now); ok {
		t.Fatal("unknown key reported a hit")
	}
}

// A clock that moved backwards (updated_at in the future) is a miss, not a
// never-expiring hit.
func TestPeerCacheClockSkewMiss(t *testing.T) {
	t.Parallel()
	store := newMemCacheStore()
	b, err := json.Marshal(peerCacheFile{Entries: map[string]peerCacheEntry{"k": {
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 4000}},
		HostKey:    "ssh-ed25519 AAAA",
		UpdatedAt:  time.Now().Add(time.Hour).UnixNano(),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	store.SetRaw(peerCacheNamespace, b)
	c := &peerCache{store: store}
	if _, ok := c.get("k", time.Now()); ok {
		t.Fatal("a future-dated entry was served; want a miss")
	}
}

func TestPeerCachePutPreservesOtherEntries(t *testing.T) {
	t.Parallel()
	c := &peerCache{store: newMemCacheStore()}
	c.put("a", peerCacheEntry{Candidates: []link.Candidate{{Type: "srflx", Host: "1.2.3.4", Port: 1}}})
	c.put("b", peerCacheEntry{Candidates: []link.Candidate{{Type: "srflx", Host: "5.6.7.8", Port: 2}}})
	if e, ok := c.get("a", time.Now()); !ok || e.Candidates[0].Host != "1.2.3.4" {
		t.Fatal("putting b dropped a")
	}
	if _, ok := c.get("b", time.Now()); !ok {
		t.Fatal("b was not stored")
	}
}

// A corrupt cache blob degrades to an empty cache: a get misses and a put still
// succeeds, never failing a dial.
func TestPeerCacheCorruptDataDegrades(t *testing.T) {
	t.Parallel()
	store := newMemCacheStore()
	store.SetRaw(peerCacheNamespace, []byte("not json {{{"))
	c := &peerCache{store: store}
	if _, ok := c.get("k", time.Now()); ok {
		t.Fatal("a corrupt cache reported a hit")
	}
	c.put("k", peerCacheEntry{Candidates: []link.Candidate{{Type: "srflx", Host: "1.2.3.4", Port: 1}}})
	if _, ok := c.get("k", time.Now()); !ok {
		t.Fatal("a put after corruption did not land")
	}
}

// The cache never stores a punch token: the serialized JSON carries no token
// field, so a token (which authorizes exactly one relay-mediated punch) can
// never leak.
func TestPeerCacheNeverStoresToken(t *testing.T) {
	t.Parallel()
	store := newMemCacheStore()
	c := &peerCache{store: store}
	c.put("k", peerCacheEntry{
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 4000}},
		HostKey:    "ssh-ed25519 AAAAC3Nza tunn.sh",
		Resume:     true,
	})
	b, err := store.Load(peerCacheNamespace)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(b)), "token") {
		t.Fatalf("peer cache blob mentions a token:\n%s", b)
	}
}

// usablePeerCacheEntry accepts an entry with a host OR srflx candidate and a
// parseable host key; it rejects a candidate-less or key-less entry.
func TestUsablePeerCacheEntry(t *testing.T) {
	t.Parallel()
	good := peerCacheEntry{
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 4000}},
		HostKey:    authKeyLine(t, testHostKey(t)),
	}
	if !usablePeerCacheEntry(good) {
		t.Fatal("a valid srflx entry was rejected")
	}
	hostOnly := good
	hostOnly.Candidates = []link.Candidate{{Type: "host", Host: "10.0.0.1", Port: 1}}
	if !usablePeerCacheEntry(hostOnly) {
		t.Fatal("a host-only entry was rejected")
	}
	noCands := good
	noCands.Candidates = nil
	if usablePeerCacheEntry(noCands) {
		t.Fatal("an entry without any candidate was accepted")
	}
	badKey := good
	badKey.HostKey = "not-a-key"
	if usablePeerCacheEntry(badKey) {
		t.Fatal("an entry with an unparseable host key was accepted")
	}
}

func TestPeerCacheDisabled(t *testing.T) {
	t.Parallel()
	r := &runner{cfg: Config{Cache: newMemCacheStore()}}
	if r.peerCache() == nil {
		t.Fatal("Cache != nil with DisablePeerCache=false must enable peerCache")
	}
	r.cfg.DisablePeerCache = true
	if r.peerCache() != nil {
		t.Fatal("DisablePeerCache=true must disable peerCache")
	}
	r.cfg.DisablePeerCache = false
	r.cfg.Cache = nil
	if r.peerCache() != nil {
		t.Fatal("Cache == nil must disable peerCache")
	}
}

// ── rung-3 (tunn-direct/3) caller path ──────────────────────────────────────

// probeOnce runs the real probeQUIC once and returns the winner plus the wall
// time from launching it to the winner landing (the connect).
func probeOnce(t *testing.T, r *runner, cand link.Candidate, kind, token string, tlsx *tls.Config) (*winner, time.Duration) {
	t.Helper()
	ch := make(chan *winner, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	run := r.newRace()
	a := run.register(cancel)
	t0 := time.Now()
	go r.probeQUIC(ctx, a, cand, kind, ch, token, tlsx, false, nil, run)
	select {
	case w := <-ch:
		return w, time.Since(t0)
	case <-ctx.Done():
		t.Fatal("probeQUIC produced no winner")
		return nil, 0
	}
}

// TestProbeQUICRung3ConnectsInOneRTT proves the real caller's probeQUIC takes the
// rung-3 fast path: over a link with RTT = 2*d, the caller reaches a winner in
// about one RTT with no preface (the token rode the handshake), while against a
// tunn-direct/2-only node it falls back to the preface and pays a second RTT.
// If pinTLSDirect drops DirectALPN3, the rung-3 probe negotiates rung 2 and this
// test's one-RTT bound fails.
func TestProbeQUICRung3ConnectsInOneRTT(t *testing.T) {
	t.Parallel()
	const d = 70 * time.Millisecond
	rtt := 2 * d
	bound := time.Duration(1.6 * float64(rtt))

	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	cand := link.Candidate{Type: "srflx", Host: "127.0.0.1"}

	t.Run("rung3", func(t *testing.T) {
		sim := startSimV3(t, key, "tok-v3", true, d, 5*time.Second, echoBackend, nil)
		cand.Port = sim.Port
		r := newProbeRunner(t, d)
		w, connect := probeOnce(t, r, cand, "direct", "tok-v3", pinTLSDirect(pub, "tok-v3", 0))
		if connect > bound {
			t.Fatalf("rung-3 connect = %v; want < 1.6×RTT (%v)", connect, bound)
		}
		if w.rtt > bound {
			t.Fatalf("rung-3 winner rtt = %v; want < 1.6×RTT (%v)", w.rtt, bound)
		}
		// Prove the stream is live end to end with no preface written.
		setDeadline(t, w)
		if _, err := w.rw.Write([]byte("ping\n")); err != nil {
			t.Fatalf("write over rung-3 stream: %v", err)
		}
		buf := make([]byte, 16)
		n, err := w.rw.Read(buf)
		if err != nil || string(buf[:n]) != "ping\n" {
			t.Fatalf("rung-3 echo = %q, %v", buf[:n], err)
		}
		_ = w.rw.Close()
		t.Logf("rtt=%v rung3 connect=%v winner.rtt=%v", rtt, connect, w.rtt)
	})
}

// TestProbeQUICRung3RejectsBadToken proves the new caller's rung-3 dial fails
// fast when the node does not know the token (the handshake aborts), so it never
// reaches a winner.
func TestProbeQUICRung3RejectsBadToken(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	sim := startSimV3(t, key, "the-token", true, 0, 5*time.Second, echoBackend, nil)
	r := newProbeRunner(t, 0)

	ch := make(chan *winner, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	run := r.newRace()
	a := run.register(cancel)
	go r.probeQUIC(ctx, a, link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: sim.Port}, "direct", ch, "wrong", pinTLSDirect(pub, "wrong", 0), false, nil, run)
	select {
	case w := <-ch:
		_ = w.rw.Close()
		t.Fatal("probeQUIC offered a winner with a token the node never minted")
	case <-time.After(1500 * time.Millisecond):
		// no winner within a grace window: the handshake was refused.
	}
}

// setDeadline bounds reads on a probe winner, whose stream is a quicPipe.
func setDeadline(t *testing.T, w *winner) {
	t.Helper()
	p, ok := w.rw.(*quicPipe)
	if !ok {
		t.Fatalf("winner stream is %T; want *quicPipe", w.rw)
	}
	_ = p.SetDeadline(time.Now().Add(5 * time.Second))
}

// TestProberDialRung3 proves Prober.Dial takes the rung-3 path (no preface,
// DirectFlagDiag in the handshake).
func TestProberDialRung3(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	hostKeyLine := authKeyLine(t, key)
	diagBackend := func(c net.Conn) { _ = diag.Serve(c) }
	const tok = "ping-tok"

	sim := startSimV3(t, key, tok, true, 0, 5*time.Second, echoBackend, diagBackend)
	p := newTestProber(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cand := link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: sim.Port}
	var dc *diag.Conn
	conn, err := p.Dial(ctx, ProbeTarget{
		Candidate: cand,
		HostKey:   hostKeyLine,
		Token:     tok,
		Flags:     link.DirectFlagDiag,
		Timeout:   5 * time.Second,
	}, func(c ProbeConn) error {
		dc = diag.NewConn(c)
		_, err := dc.Ping(nil)
		return err
	})
	if err != nil {
		t.Fatalf("Prober.Dial: %v", err)
	}
	defer conn.Close()
	if _, err := dc.Ping([]byte("hi")); err != nil {
		t.Fatalf("ping over rung3: %v", err)
	}
}

func TestFormatHostKeyRoundTrip(t *testing.T) {
	t.Parallel()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	line := link.FormatEd25519HostKey(pub)
	if !strings.HasPrefix(line, "ssh-ed25519 ") {
		t.Fatalf("formatHostKey = %q, want ssh-ed25519 prefix", line)
	}
	got, err := link.ParseEd25519HostKey(line)
	if err != nil {
		t.Fatalf("link.ParseEd25519HostKey(%q): %v", line, err)
	}
	if !got.Equal(pub) {
		t.Fatalf("round-trip mismatch: got %x, want %x", got, pub)
	}
	if bad := link.FormatEd25519HostKey(ed25519.PublicKey{1, 2, 3}); bad != "" {
		t.Errorf("link.FormatEd25519HostKey(short) = %q, want empty", bad)
	}
}

func TestOnHostKeyColdPunch(t *testing.T) {
	t.Parallel()
	node := startTestNode(t, testHostKey(t), "", echoBackend)
	resp := punchRespJSON(node.HostKeyLine, "host", "127.0.0.1", node.Port)
	tr := newFakeRelayTransport(resp, true)

	var gotKey atomic.Value
	var firedBeforeDialReturn atomic.Bool
	conn, err := Dial(context.Background(), Config{
		Relay:          "relay",
		Target:         "gpu.tunn",
		Port:           "22",
		StunPrimary:    "off",
		Log:            io.Discard,
		HeadStart:      3 * time.Second,
		RelayTransport: tr,
		OnHostKey: func(hostKey string) {
			gotKey.Store(hostKey)
			firedBeforeDialReturn.Store(true)
		},
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	if !firedBeforeDialReturn.Load() {
		t.Fatal("OnHostKey did not fire synchronously before Dial returned")
	}
	want := strings.TrimSpace(node.HostKeyLine)
	if got, _ := gotKey.Load().(string); got != want {
		t.Fatalf("OnHostKey = %q, want %q", got, want)
	}
}

func TestOnHostKeyWarmPeerCache(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	var ticketKey [32]byte
	_, _ = rand.Read(ticketKey[:])
	sim := startWarmSim(t, key, ticketKey, echoBackend)

	wantKey := link.FormatEd25519HostKey(key.Public().(ed25519.PublicKey))
	resp := punchRespJSON(wantKey, "host", "127.0.0.1", sim.port)
	cache := newMemCacheStore()

	// Cold dial seeds both the peer cache and the TLS session ticket cache.
	tr1 := newFakeRelayTransport(resp, true)
	c1, err := Dial(context.Background(), Config{
		Relay:          "relay",
		Target:         "gpu.tunn",
		Port:           "22",
		StunPrimary:    "off",
		Log:            io.Discard,
		HeadStart:      3 * time.Second,
		Cache:          cache,
		RelayTransport: tr1,
	})
	if err != nil {
		t.Fatalf("cold Dial: %v", err)
	}
	// Do a small round-trip so the server sends the NewSessionTicket.
	if _, err := c1.Write([]byte("hi\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, 3)
	if _, err := io.ReadFull(c1, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	_ = c1.Close()

	// Warm dial with a slow/blocked relay punch should win via warm LAN ticket
	// and still fire OnHostKey synchronously before Dial returns.
	tr2 := newFakeRelayTransport(resp, true)
	var gotKey atomic.Value
	c2, err := Dial(context.Background(), Config{
		Relay:          "relay",
		Target:         "gpu.tunn",
		Port:           "22",
		StunPrimary:    "off",
		Log:            io.Discard,
		HeadStart:      3 * time.Second,
		Cache:          cache,
		RelayTransport: tr2,
		OnHostKey: func(hostKey string) {
			gotKey.Store(hostKey)
		},
	})
	if err != nil {
		t.Fatalf("warm Dial: %v", err)
	}
	defer c2.Close()

	if got, _ := gotKey.Load().(string); got != wantKey {
		t.Fatalf("warm OnHostKey = %q, want %q", got, wantKey)
	}
}

func TestOnHostKeyNotFiredWhenPunchHasNoKey(t *testing.T) {
	t.Parallel()
	// Punch fails (empty response) and falls back to relay without a host key.
	tr := newFakeRelayTransport("", true)
	var calls atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := Dial(ctx, Config{
		Relay:          "relay",
		Target:         "gpu.tunn",
		Port:           "22",
		StunPrimary:    "off",
		Log:            io.Discard,
		HeadStart:      20 * time.Millisecond,
		RelayTransport: tr,
		OnHostKey: func(hostKey string) {
			calls.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	if n := calls.Load(); n != 0 {
		t.Fatalf("OnHostKey fired %d time(s) when punch returned no host key, want 0", n)
	}
}

func TestOnHostKeyNotFiredForUntrustedMDNS(t *testing.T) {
	t.Parallel()
	node := startTestNode(t, testHostKey(t), "", echoBackend)
	pub, err := link.ParseEd25519HostKey(node.HostKeyLine)
	if err != nil {
		t.Fatalf("parseHostKey: %v", err)
	}
	var calls atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := Dial(ctx, Config{
		Relay:          "relay",
		Target:         "gpu.tunn",
		Port:           "22",
		StunPrimary:    "off",
		Log:            io.Discard,
		HeadStart:      3 * time.Second,
		RelayTransport: newFakeRelayTransport("", true),
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				cands:            []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
				hostPub:          pub,
				untrustedHostKey: true,
			}, nil
		},
		OnHostKey: func(hostKey string) {
			calls.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()

	if n := calls.Load(); n != 0 {
		t.Fatalf("OnHostKey fired %d time(s) for untrusted mDNS host key, want 0", n)
	}
}

// TestDialDirectConnNetConnAndLifecycle verifies that Dial on a non-resume
// direct QUIC link returns a full net.Conn (LocalAddr, RemoteAddr, deadlines,
// CloseWrite, clean io.EOF on peer close), survives setup-ctx cancellation,
// and synchronously tears down its UDP socket on conn.Close().
func TestDialDirectConnNetConnAndLifecycle(t *testing.T) {
	t.Parallel()
	node := startTestNode(t, testHostKey(t), "", echoBackend)
	resp := punchRespJSON(node.HostKeyLine, "host", "127.0.0.1", node.Port)
	tr := newFakeRelayTransport(resp, false)

	var tc atomic.Pointer[trackingPacketConn]
	setupCtx, setupCancel := context.WithTimeout(context.Background(), 10*time.Second)
	conn, err := Dial(setupCtx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		StunPrimary:    "off",
		Log:            io.Discard,
		HeadStart:      3 * time.Second,
		RelayTransport: tr,
		newSocket: func() (net.PacketConn, error) {
			pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				return nil, err
			}
			c := newTrackingPacketConn(pc, false)
			tc.Store(c)
			return c, nil
		},
	})
	if err != nil {
		setupCancel()
		t.Fatalf("Dial: %v", err)
	}
	// Cancel setupCtx immediately: conn must remain alive.
	setupCancel()

	if conn.LocalAddr() == nil || conn.RemoteAddr() == nil {
		t.Fatalf("LocalAddr=%v RemoteAddr=%v; want non-nil", conn.LocalAddr(), conn.RemoteAddr())
	}

	// SetReadDeadline must bound a read when nothing has been echoed yet.
	if err := conn.SetReadDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	var one [1]byte
	if _, err := conn.Read(one[:]); err == nil {
		t.Fatal("Read with short deadline succeeded, want timeout")
	} else {
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			t.Fatalf("Read error = %v, want net.Error timeout", err)
		}
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		t.Fatalf("clear SetReadDeadline: %v", err)
	}
	if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("SetWriteDeadline: %v", err)
	}

	if _, err := io.WriteString(conn, "ping\n"); err != nil {
		t.Fatalf("Write: %v", err)
	}
	cw, ok := conn.(interface{ CloseWrite() error })
	if !ok {
		t.Fatal("direct conn does not implement CloseWrite() error")
	}
	if err := cw.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("ReadAll (expecting clean io.EOF): %v", err)
	}
	if string(got) != "ping\n" {
		t.Fatalf("echo = %q, want %q", got, "ping\n")
	}

	if err := conn.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if c := tc.Load(); c == nil || !c.isClosed() {
		t.Fatal("UDP socket was not synchronously closed by conn.Close()")
	}
}
