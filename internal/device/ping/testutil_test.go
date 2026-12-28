package ping

import (
	"context"
	"crypto/ed25519"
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
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/linktest"
	"tunn.sh/internal/x/stun"
)

func hasCandidateType(cands []link.Candidate, typ string) bool {
	for _, c := range cands {
		if c.Type == typ {
			return true
		}
	}
	return false
}

// testHostKeyLine mints a valid ed25519 authorized_keys line.
func testHostKeyLine(t *testing.T) string {
	t.Helper()
	return linktest.AuthKeyLine(t, linktest.TestHostKey(t))
}

func loopbackUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	return pc
}

func blackholeUDPPort(t *testing.T) int {
	t.Helper()
	bh := loopbackUDP(t)
	t.Cleanup(func() { _ = bh.Close() })
	return bh.LocalAddr().(*net.UDPAddr).Port
}

// blackholeCands returns n unreachable host candidates (TEST-NET-1).
func blackholeCands(n int) []link.Candidate {
	out := make([]link.Candidate, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, link.Candidate{Type: "host", Host: fmt.Sprintf("192.0.2.%d", i+1), Port: 9})
	}
	return out
}

// diagNodeKey starts a loopback node sim whose direct leg serves diag with token.
func diagNodeKey(t *testing.T, token string) (*linktest.TestNode, ed25519.PrivateKey) {
	t.Helper()
	key := linktest.TestHostKey(t)
	node := linktest.StartTestNode(t, key, token, func(c net.Conn) { _ = diag.Serve(c) })
	return node, key
}

// fakePingTransport is a configurable RelayTransport + DiagTransport for ping tests.
type fakePingTransport struct {
	linktest.StubRelayTransport
	resolve      proto.ResolveInfo
	resolveErr   error
	resolveDelay time.Duration
	resolveHook  func(context.Context)

	punchCands    []link.Candidate
	punchErr      error
	hostKey       string
	startGate     <-chan struct{}
	punchStarted  chan struct{}
	punchCanceled chan struct{}
	respGate      <-chan struct{}
	onExchange    func(link.PunchReq)

	relays   link.RelayResp
	relayErr error

	diag      diag.Stream
	diagErr   error
	diagDelay time.Duration

	punchCalls   atomic.Int64
	relayCalls   atomic.Int32
	lastPunch    atomic.Pointer[link.PunchReq]
	respReturned atomic.Bool
}

func (f *fakePingTransport) StartPunch(ctx context.Context) (link.RelayPunch, error) {
	f.punchCalls.Add(1)
	if f.punchStarted != nil {
		select {
		case f.punchStarted <- struct{}{}:
		default:
		}
	}
	if f.startGate != nil {
		select {
		case <-f.startGate:
		case <-ctx.Done():
			if f.punchCanceled != nil {
				select {
				case f.punchCanceled <- struct{}{}:
				default:
				}
			}
			return nil, ctx.Err()
		}
	}
	if f.punchErr != nil {
		return nil, f.punchErr
	}
	return &fakePunch{tr: f}, nil
}

func (f *fakePingTransport) Relay(context.Context, link.RelayReq) (link.RelayResp, error) {
	f.relayCalls.Add(1)
	return f.relays, f.relayErr
}

func (f *fakePingTransport) DialRelay(context.Context) (link.Duplex, error) {
	return nil, errors.New("no relay")
}

func (f *fakePingTransport) Resolve(ctx context.Context) (proto.ResolveInfo, error) {
	if f.resolveHook != nil {
		f.resolveHook(ctx)
	}
	if f.resolveDelay > 0 {
		select {
		case <-time.After(f.resolveDelay):
		case <-ctx.Done():
			return proto.ResolveInfo{}, ctx.Err()
		}
	}
	return f.resolve, f.resolveErr
}

func (f *fakePingTransport) DialDiag(ctx context.Context) (diag.Stream, error) {
	if f.diagDelay > 0 {
		select {
		case <-time.After(f.diagDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.diagErr != nil {
		return nil, f.diagErr
	}
	return f.diag, nil
}

type fakePunch struct{ tr *fakePingTransport }

func (p *fakePunch) Exchange(req link.PunchReq) (link.PunchResp, error) {
	r := req
	p.tr.lastPunch.Store(&r)
	if p.tr.onExchange != nil {
		p.tr.onExchange(req)
	}
	if p.tr.respGate != nil {
		<-p.tr.respGate
	}
	p.tr.respReturned.Store(true)
	return link.PunchResp{OK: true, HostKey: p.tr.hostKey, Candidates: p.tr.punchCands}, nil
}

func (p *fakePunch) Close() error { return nil }

// newWakeNodeTransport answers PunchReq by spraying node PunchPing packets at
// the caller candidates, optionally holding PunchResp behind respGate.
func newWakeNodeTransport(hostKey string, cands []link.Candidate, nodeTr *quic.Transport, respGate <-chan struct{}) *fakePingTransport {
	return &fakePingTransport{
		hostKey:    hostKey,
		punchCands: cands,
		respGate:   respGate,
		relayErr:   errors.New("no relay"),
		onExchange: func(req link.PunchReq) {
			sprayNodePunchPing(nodeTr, req.Token, req.Candidates)
		},
	}
}

// sprayNodePunchPing writes a node PunchPing to each caller candidate several
// times so a single dropped loopback datagram under -race/parallel load cannot
// lose the reverse punch.
func sprayNodePunchPing(tr *quic.Transport, tok string, cands []link.Candidate) {
	pkt := link.EncodePunchProbe(link.PunchKindPing, tok)
	for i := 0; i < 5; i++ {
		for _, c := range cands {
			if a, err := net.ResolveUDPAddr("udp", net.JoinHostPort(c.Host, fmt.Sprint(c.Port))); err == nil {
				_, _ = tr.WriteTo(pkt, a)
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
}

type fakeDiagStream struct{ reason string }

func (f *fakeDiagStream) Read([]byte) (int, error)    { return 0, io.EOF }
func (f *fakeDiagStream) Write(b []byte) (int, error) { return len(b), nil }
func (f *fakeDiagStream) CloseWrite() error           { return nil }
func (f *fakeDiagStream) Close() error                { return nil }
func (f *fakeDiagStream) Reason() string              { return f.reason }

type recordingPacketConn struct {
	net.PacketConn
	mu     sync.Mutex
	dialed map[string]bool
	onIP   func(ip string)
}

func (c *recordingPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if ua, ok := addr.(*net.UDPAddr); ok {
		ip := ua.IP.String()
		c.mu.Lock()
		c.dialed[ip] = true
		c.mu.Unlock()
		if c.onIP != nil {
			c.onIP(ip)
		}
		if !ua.IP.IsLoopback() {
			return len(p), nil
		}
	}
	return c.PacketConn.WriteTo(p, addr)
}

func (c *recordingPacketConn) seen() map[string]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]bool, len(c.dialed))
	for k, v := range c.dialed {
		out[k] = v
	}
	return out
}

func newTestPinger(t *testing.T, tr link.RelayTransport) *pinger {
	t.Helper()
	p, _ := newTestPingerWithAddr(t, tr)
	return p
}

func newTestPingerWithAddr(t *testing.T, tr link.RelayTransport) (*pinger, *net.UDPAddr) {
	t.Helper()
	pc := loopbackUDP(t)
	localAddr := pc.LocalAddr().(*net.UDPAddr)
	return initTestPinger(t, tr, pc, dial.ProberConfig{
		NewSocket: func() (net.PacketConn, error) { return pc, nil },
	}), localAddr
}

func newRecordingTestPinger(t *testing.T, tr link.RelayTransport, hasPublicV6, hasLocalV6 bool, onIP func(string)) (*pinger, *recordingPacketConn) {
	t.Helper()
	pc := loopbackUDP(t)
	rec := &recordingPacketConn{PacketConn: pc, dialed: map[string]bool{}, onIP: onIP}
	p := initTestPinger(t, tr, pc, dial.ProberConfig{
		NewSocket:   func() (net.PacketConn, error) { return rec, nil },
		HasPublicV6: func() bool { return hasPublicV6 },
		HasLocalV6:  func() bool { return hasLocalV6 },
	})
	return p, rec
}

func initTestPinger(t *testing.T, tr link.RelayTransport, pc net.PacketConn, pcfg dial.ProberConfig) *pinger {
	t.Helper()
	prober := dial.NewProber(pcfg)
	if err := prober.Init(context.Background()); err != nil {
		_ = pc.Close()
		t.Fatalf("prober.Init: %v", err)
	}
	t.Cleanup(prober.Close)
	p := &pinger{
		cfg:       PingConfig{Target: "gpu", Count: 1, CacheDir: t.TempDir(), Log: io.Discard},
		transport: tr,
		prober:    prober,
	}
	if f, ok := tr.(*fakePingTransport); ok && f.hostKey == "" {
		f.hostKey = testHostKeyLine(t)
	}
	if dt, ok := tr.(DiagTransport); ok {
		p.diagTrans = dt
	}
	return p
}

func stubColdSeams(p *pinger, punchCh <-chan net.Addr, stubSpray bool) {
	if punchCh == nil {
		punchCh = make(chan net.Addr)
	}
	p.watchPunchFn = func(string) <-chan net.Addr { return punchCh }
	p.unwatchPunchFn = func(string) {}
	if stubSpray {
		p.sprayFn = func(context.Context, []link.Candidate, string, time.Duration) {}
	}
}

func newCountedLiveDiag(detail string, closed *atomic.Int32) *liveDiag {
	return &liveDiag{
		cand: detail,
		close: func() error {
			if closed != nil {
				closed.Add(1)
			}
			return nil
		},
	}
}

func waitAtomicPos(t *testing.T, v *atomic.Int32, desc string) {
	t.Helper()
	if v.Load() > 0 {
		return
	}
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if v.Load() > 0 {
				return
			}
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", desc)
		}
	}
}

type staticPingNetMonitor struct{ fp string }

func (m staticPingNetMonitor) Subscribe(context.Context) (<-chan link.NetChange, func()) {
	return nil, func() {}
}
func (m staticPingNetMonitor) Fingerprint() string { return m.fp }

func seedPingNATCache(t *testing.T, store *linktest.MemCacheStore, fp, primary, secondary string, noHairpin bool) {
	t.Helper()
	resolvedPrimary, resolvedSecondaries := stun.ResolveLegs(stun.LegsConfig{
		Primary:   primary,
		Secondary: secondary,
	})
	normSecParts := make([]string, 0, len(resolvedSecondaries))
	for _, s := range resolvedSecondaries {
		if trimmed := strings.ToLower(strings.TrimSpace(s)); trimmed != "" {
			normSecParts = append(normSecParts, trimmed)
		}
	}
	key := fp + "\x00" + strings.ToLower(strings.TrimSpace(resolvedPrimary)) + "\x00" + strings.Join(normSecParts, ",")
	type entry struct {
		Class     string `json:"class"`
		NoHairpin bool   `json:"no_hairpin,omitempty"`
		UpdatedAt int64  `json:"updated_at"`
	}
	b, err := json.Marshal(struct {
		Entries map[string]entry `json:"entries"`
	}{
		Entries: map[string]entry{
			key: {Class: "cone", NoHairpin: noHairpin, UpdatedAt: time.Now().UnixNano()},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update("nat", func([]byte) ([]byte, error) { return b, nil }); err != nil {
		t.Fatal(err)
	}
}

func newTestPingerWithCache(t *testing.T, tr link.RelayTransport, store link.CacheStore, netMon link.NetMonitor, stunPrimary, stunSecondary string) *pinger {
	t.Helper()
	pc := loopbackUDP(t)
	p, err := newPinger(PingConfig{
		Count:         1,
		Cache:         store,
		StunPrimary:   stunPrimary,
		StunSecondary: stunSecondary,
		Transport:     tr,
		NewSocket:     func() (net.PacketConn, error) { return pc, nil },
		netMonitor:    netMon,
	})
	if err != nil {
		_ = pc.Close()
		t.Fatal(err)
	}
	if err := p.prober.Init(context.Background()); err != nil {
		_ = pc.Close()
		t.Fatal(err)
	}
	t.Cleanup(p.prober.Close)
	return p
}

func buildPeerRelayProbeTarget(t *testing.T, p *pinger, key ed25519.PrivateKey, vni uint32, tok, bindTok, name string, cands []link.Candidate, timeout time.Duration) []dial.ProbeTarget {
	t.Helper()
	srflx := &link.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 50000}
	targets := p.prober.PeerRelayTargets(context.Background(), srflx, []link.RelayOffer{{
		Name:          name,
		VNI:           vni,
		Token:         bindTok,
		TargetHostKey: linktest.AuthKeyLine(t, key),
		PunchToken:    tok,
		Candidates:    cands,
	}}, link.DirectFlagDiag, nil)
	if len(targets) != len(cands) {
		t.Fatalf("PeerRelayTargets returned %d targets; want %d", len(targets), len(cands))
	}
	for i := range targets {
		targets[i].Timeout = timeout
	}
	return targets
}
