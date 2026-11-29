package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

// testHostKeyLine mints a valid ed25519 authorized_keys line, the shape a
// node's PunchResp.HostKey carries.
func testHostKeyLine(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
}

// fakePingTransport is a scripted RelayTransport + DiagTransport: it answers the
// punch, relay, resolve and diag calls from fixed values, so the runner's
// decision logic can be exercised without a node.
type fakePingTransport struct {
	resolve    proto.ResolveInfo
	resolveErr error
	punchCands []proto.Candidate
	punchErr   error
	hostKey    string
	relays     proto.RelayResp
	relayErr   error
	diag       DiagStream
	diagErr    error
}

func (f *fakePingTransport) StartPunch(context.Context) (RelayPunch, error) {
	if f.punchErr != nil {
		return nil, f.punchErr
	}
	return &fakePunch{resp: proto.PunchResp{OK: true, HostKey: f.hostKey, Candidates: f.punchCands}}, nil
}
func (f *fakePingTransport) DialRelay(context.Context) (duplex, error) {
	return nil, errors.New("no relay")
}
func (f *fakePingTransport) Relay(context.Context, proto.RelayReq) (proto.RelayResp, error) {
	return f.relays, f.relayErr
}
func (f *fakePingTransport) Resolve(context.Context) (proto.ResolveInfo, error) {
	return f.resolve, f.resolveErr
}
func (f *fakePingTransport) DialDiag(context.Context) (DiagStream, error) {
	if f.diagErr != nil {
		return nil, f.diagErr
	}
	return f.diag, nil
}

// hostKey is set by the caller via newFakeTransport, since it needs a *testing.T.
type fakePunch struct{ resp proto.PunchResp }

func (p *fakePunch) Exchange(proto.PunchReq) (proto.PunchResp, error) { return p.resp, nil }
func (p *fakePunch) Close() error                                     { return nil }

// newTestPinger builds a pinger wired to a real loopback UDP socket + QUIC
// transport (so routes that dial behave like production) and a scripted
// transport.
func newTestPinger(t *testing.T, tr RelayTransport) *pinger {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	p := &pinger{cfg: PingConfig{Target: "gpu", Count: 1, Log: io.Discard}, transport: tr}
	if f, ok := tr.(*fakePingTransport); ok && f.hostKey == "" {
		f.hostKey = testHostKeyLine(t)
	}
	if dt, ok := tr.(DiagTransport); ok {
		p.diagTrans = dt
	}
	p.pc = pc
	p.tr = &quic.Transport{Conn: pc}
	p.closed = make(chan struct{})
	t.Cleanup(func() {
		close(p.closed)
		_ = p.tr.Close()
		_ = pc.Close()
	})
	p.stunCh = make(chan datagram, 8)
	p.stunPC = &stunConn{tr: p.tr, ch: p.stunCh, closed: p.closed}
	return p
}

// ── WAN route classification ─────────────────────────────────────────────────

func TestRouteWANCallerSymmetric(t *testing.T) {
	tr := &fakePingTransport{}
	p := newTestPinger(t, tr)
	got := p.routeWAN(context.Background(), &proto.Candidate{Type: "srflx"}, stun.NATSymmetric, proto.ResolveInfo{})
	if got.Status != StatusSkipped || got.Detail != "caller symmetric NAT" {
		t.Fatalf("routeWAN = %+v; want skipped caller symmetric NAT", got)
	}
}

func TestRouteWANNoCallerSrflx(t *testing.T) {
	tr := &fakePingTransport{}
	p := newTestPinger(t, tr)
	got := p.routeWAN(context.Background(), nil, stun.NATCone, proto.ResolveInfo{})
	if got.Status != StatusSkipped || got.Detail != "no caller srflx" {
		t.Fatalf("routeWAN = %+v; want skipped no caller srflx", got)
	}
}

func TestRouteWANNodeSymmetric(t *testing.T) {
	tr := &fakePingTransport{}
	p := newTestPinger(t, tr)
	got := p.routeWAN(context.Background(), &proto.Candidate{Type: "srflx"}, stun.NATCone, proto.ResolveInfo{NAT: stun.NATSymmetric})
	if got.Status != StatusSkipped || got.Detail != "node symmetric NAT" {
		t.Fatalf("routeWAN = %+v; want skipped node symmetric NAT", got)
	}
}

func TestRouteWANNoNodeSrflx(t *testing.T) {
	tr := &fakePingTransport{punchCands: []proto.Candidate{{Type: "host", Host: "10.0.0.1", Port: 9999}}}
	p := newTestPinger(t, tr)
	got := p.routeWAN(context.Background(), &proto.Candidate{Type: "srflx"}, stun.NATCone, proto.ResolveInfo{})
	if got.Status != StatusSkipped || got.Detail != "no node srflx" {
		t.Fatalf("routeWAN = %+v; want skipped no node srflx", got)
	}
}

func TestRouteLANNoHostCandidates(t *testing.T) {
	tr := &fakePingTransport{punchCands: []proto.Candidate{{Type: "srflx", Host: "203.0.113.5", Port: 5000}}}
	p := newTestPinger(t, tr)
	got := p.routeLAN(context.Background(), nil)
	if got.Status != StatusSkipped || got.Detail != "no host candidates" {
		t.Fatalf("routeLAN = %+v; want skipped no host candidates", got)
	}
}

func TestRouteLANPunchFails(t *testing.T) {
	tr := &fakePingTransport{punchErr: errors.New("punch refused")}
	p := newTestPinger(t, tr)
	got := p.routeLAN(context.Background(), nil)
	if got.Status != StatusFailed || !strings.Contains(got.Detail, "punch refused") {
		t.Fatalf("routeLAN = %+v; want failed on punch", got)
	}
}

func TestRoutePeerNoRelay(t *testing.T) {
	tr := &fakePingTransport{relays: proto.RelayResp{Error: "no peer relay available"}}
	p := newTestPinger(t, tr)
	got := p.routePeer(context.Background(), nil)
	if got.Status != StatusSkipped || got.Detail != "no peer relay available" {
		t.Fatalf("routePeer = %+v; want skipped no peer relay available", got)
	}
}

// ── the runner: old node and resolve failure ─────────────────────────────────

func TestPingOldNodeAllRoutesUnsupported(t *testing.T) {
	t.Setenv("TUNN_STUN", "off")
	tr := &fakePingTransport{resolve: proto.ResolveInfo{Name: "gpu", Streams: []string{proto.StreamSSH}}}
	res, err := Ping(context.Background(), PingConfig{
		Target:    "gpu",
		Count:     1,
		transport: tr,
		newSocket: func() (net.PacketConn, error) { return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}) },
	})
	if err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if len(res.Routes) != 4 {
		t.Fatalf("routes = %d; want 4", len(res.Routes))
	}
	for _, rt := range res.Routes {
		if rt.Status != StatusSkipped || rt.Detail != "unsupported (old node)" {
			t.Fatalf("route %s = %+v; want skipped unsupported (old node)", rt.Route, rt)
		}
	}
	if !strings.Contains(res.Verdict, "old node") {
		t.Fatalf("verdict = %q; want it to name the old node", res.Verdict)
	}
}

func TestPingResolveError(t *testing.T) {
	t.Setenv("TUNN_STUN", "off")
	tr := &fakePingTransport{resolveErr: errors.New("gpu: no such node")}
	_, err := Ping(context.Background(), PingConfig{
		Target:    "gpu",
		transport: tr,
		newSocket: func() (net.PacketConn, error) { return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}) },
	})
	if err == nil || !strings.Contains(err.Error(), "no such node") {
		t.Fatalf("Ping err = %v; want the resolve error", err)
	}
}

func TestPingNonDiagTransport(t *testing.T) {
	_, err := Ping(context.Background(), PingConfig{Target: "gpu", transport: &plainTransport{}})
	if err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("Ping err = %v; want diagnostics-not-supported", err)
	}
}

// plainTransport implements only RelayTransport (no DiagTransport).
type plainTransport struct{}

func (plainTransport) StartPunch(context.Context) (RelayPunch, error) { return nil, errors.New("x") }
func (plainTransport) DialRelay(context.Context) (duplex, error)      { return nil, errors.New("x") }
func (plainTransport) Relay(context.Context, proto.RelayReq) (proto.RelayResp, error) {
	return proto.RelayResp{}, errors.New("x")
}

// ── verdict ──────────────────────────────────────────────────────────────────

func TestVerdictFastestDirect(t *testing.T) {
	routes := []RouteResult{
		{Route: RouteLAN, Status: StatusOK, MinMs: 2},
		{Route: RoutePeer, Status: StatusSkipped, Detail: "no peer relay available"},
		{Route: RouteCentral, Status: StatusOK, MinMs: 40},
	}
	got := verdict(routes)
	if !strings.Contains(got, "direct-lan") || !strings.Contains(got, "20.0x faster") {
		t.Fatalf("verdict = %q", got)
	}
}

func TestVerdictCentralFastest(t *testing.T) {
	routes := []RouteResult{
		{Route: RoutePeer, Status: StatusOK, MinMs: 60},
		{Route: RouteCentral, Status: StatusOK, MinMs: 20},
	}
	got := verdict(routes)
	if got != "fastest: central (20.0ms)" {
		t.Fatalf("verdict = %q", got)
	}
}

func TestVerdictCentralDown(t *testing.T) {
	routes := []RouteResult{
		{Route: RouteLAN, Status: StatusOK, MinMs: 1},
		{Route: RouteCentral, Status: StatusFailed, Detail: "unreachable"},
	}
	got := verdict(routes)
	if !strings.Contains(got, "direct-lan") || !strings.Contains(got, "unreachable") {
		t.Fatalf("verdict = %q", got)
	}
}

func TestVerdictNothingAnswered(t *testing.T) {
	routes := []RouteResult{{Route: RouteLAN, Status: StatusFailed, Detail: "unreachable"}}
	if got := verdict(routes); !strings.Contains(got, "no route") {
		t.Fatalf("verdict = %q", got)
	}
}

// ── formatting ───────────────────────────────────────────────────────────────

func sampleResult() PingResult {
	return PingResult{
		Target: "gpu", CallerNAT: "cone", NodeNAT: "cone", Region: "fra",
		Routes: []RouteResult{
			{Route: RouteLAN, Status: StatusOK, Detail: "10.0.0.5:53412", Count: 5, MinMs: 0.4, AvgMs: 0.6, P95Ms: 1.1},
			{Route: RouteWAN, Status: StatusSkipped, Detail: "node symmetric NAT"},
			{Route: RoutePeer, Status: StatusOK, Detail: "via mac", Count: 5, MinMs: 12.3, AvgMs: 15.1, P95Ms: 22.0, UpMbs: 3.2, DownMbs: 9.9},
			{Route: RouteCentral, Status: StatusOK, Detail: "relay", Count: 5, MinMs: 41.0, AvgMs: 44.2, P95Ms: 60.5},
		},
		Verdict: "fastest: direct-lan (0.4ms vs central 41.0ms, 102.5x faster)",
	}
}

func TestWriteHuman(t *testing.T) {
	var b strings.Builder
	sampleResult().WriteHuman(&b)
	out := b.String()
	for _, want := range []string{"tunn ping gpu", "you cone", "node cone",
		"direct-lan", "10.0.0.5:53412", "0.4 / 0.6 / 1.1", "direct-wan", "node symmetric NAT",
		"peer-relay", "via mac", "up/down MB/s", "3.2 / 9.9", "central",
		"fastest: direct-lan"} {
		if !strings.Contains(out, want) {
			t.Fatalf("human output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "region") {
		t.Errorf("human output must not name a region:\n%s", out)
	}
}

func TestWriteHumanNoBwOmitsColumn(t *testing.T) {
	res := PingResult{
		Target: "gpu",
		Routes: []RouteResult{
			{Route: RouteLAN, Status: StatusOK, Detail: "10.0.0.5:53412", Count: 5, MinMs: 0.4, AvgMs: 0.6, P95Ms: 1.1},
			{Route: RouteCentral, Status: StatusOK, Detail: "relay", Count: 5, MinMs: 41, AvgMs: 44, P95Ms: 60},
		},
		Verdict: "fastest: direct-lan (0.4ms vs central 41.0ms, 102.5x faster)",
	}
	var b strings.Builder
	res.WriteHuman(&b)
	if strings.Contains(b.String(), "up/down MB/s") {
		t.Fatalf("human output should omit the bw column when no --bw ran:\n%s", b.String())
	}
}

func TestWriteJSONRoundTrips(t *testing.T) {
	var b strings.Builder
	if err := sampleResult().WriteJSON(&b); err != nil {
		t.Fatal(err)
	}
	var got PingResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(b.String())), &got); err != nil {
		t.Fatalf("json: %v\n%s", err, b.String())
	}
	if got.Target != "gpu" || got.CallerNAT != "cone" || len(got.Routes) != 4 {
		t.Fatalf("round-tripped = %+v", got)
	}
	if got.Routes[0].MinMs != 0.4 || got.Routes[2].DownMbs != 9.9 {
		t.Fatalf("round-tripped routes = %+v", got.Routes)
	}
}
