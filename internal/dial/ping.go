package dial

// This file implements `tunn ping`: an active, non-short-circuiting diagnostic
// that measures every route to a node — LAN direct (host candidates), WAN hole
// punch (srflx candidates), in-room Peer Relay (via an R the relay offers), and
// the Central Relay — and prints a side-by-side comparison and a verdict.
//
// `tunn dial` races those routes and aborts the losers, so it can never tell a
// user whether LAN/WAN/Peer Relay actually beat the Central Relay, or why a
// faster route failed. `tunn ping` runs each route independently on its own
// one-time punch token (the node consumes a token per accepted direct session,
// so a shared token could only ever admit one route) and reports RTT
// (min/avg/p95) and, with --bw, bounded upload/download throughput per route.
//
// The diagnostic protocol itself (echo pings and memory-only bandwidth phases)
// lives in internal/diag and is served identically over a direct QUIC leg
// (proto.DirectFlagDiag), a peer-relay leg spliced through R, and the central
// relay (proto.StreamDiag) — so there is no route-specific diagnostic code.

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/netiface"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

// Route names, as printed in the human table and in --json.
const (
	RouteLAN     = "direct-lan" // a host candidate (same LAN)
	RouteWAN     = "direct-wan" // an srflx candidate via UDP hole punching
	RoutePeer    = "peer-relay" // spliced through an in-room relay R
	RouteCentral = "central"    // the Fly relay's data plane
)

// Route statuses.
const (
	StatusOK      = "ok"
	StatusSkipped = "skipped"
	StatusFailed  = "failed"
)

// pingPayload is the opaque payload every echo probe carries; the node echoes
// it byte for byte, and diag.Conn rejects a mismatched reply.
var pingPayload = []byte("tunn-ping")

const (
	// bwPhase is the length of each --bw upload and download phase.
	bwPhase = 2 * time.Second
	// wanSprayWindow is how long the caller sprays punch probes at a WAN
	// (srflx) or peer-relay candidate before dialing it, opening its own NAT
	// pinhole and the peer's.
	wanSprayWindow = 500 * time.Millisecond
	// perProbeTimeout bounds each echo probe once a session is open.
	perProbeTimeout = 3 * time.Second
)

// errUnsupported is the outcome when a route's peer cannot serve the diagnostic
// stream (an old node or an old relay): reported as "unsupported (old node)"
// rather than a bare timeout, and it stops the route's candidate loop at once.
var errUnsupported = errors.New("unsupported (old node)")

// PingConfig configures one `tunn ping` run.
type PingConfig struct {
	Relay         string   // relay ssh host (or host:port): "tunn.sh"
	Target        string   // the node as the user named it: "gpu" or "tunn.sh+gpu"
	SSH           []string // ssh command prefix (TUNN_SSH), default ["ssh"]
	CacheDir      string   // ControlMaster socket directory (TUNN_CACHE)
	StunPrimary   string   // STUN mapping server (TUNN_STUN); "" derives, "off" disables
	StunSecondary string   // second STUN server for symmetric-NAT detection
	Count         int      // echo probes per route (default 5)
	Bw            bool     // also measure bounded upload/download throughput
	Log           io.Writer

	// transport overrides the relay-side transport (a test seam). Nil selects
	// the desktop stock-ssh transport.
	transport RelayTransport
	// newSocket overrides the caller's UDP socket (a test seam).
	newSocket func() (net.PacketConn, error)
}

// RouteResult is one route's outcome.
type RouteResult struct {
	Route  string `json:"route"`
	Status string `json:"status"`
	// Detail names the winning endpoint (a candidate, "via <R>", "region <r>")
	// for an ok route, or the skip/failure reason otherwise.
	Detail string `json:"detail,omitempty"`
	// Count is the echo probes that returned; Lost those that did not; the
	// three RTT values are milliseconds.
	Count int     `json:"count,omitempty"`
	Lost  int     `json:"lost,omitempty"`
	MinMs float64 `json:"min_ms,omitempty"`
	AvgMs float64 `json:"avg_ms,omitempty"`
	P95Ms float64 `json:"p95_ms,omitempty"`
	// UpMbs and DownMbs are the --bw throughput in megabytes per second.
	UpMbs   float64 `json:"up_mbs,omitempty"`
	DownMbs float64 `json:"down_mbs,omitempty"`
	// Error repeats a failure detail for a machine consumer.
	Error string `json:"error,omitempty"`
}

// PingResult is one whole comparison.
type PingResult struct {
	Target    string        `json:"target"`
	CallerNAT string        `json:"caller_nat,omitempty"`
	NodeNAT   string        `json:"node_nat,omitempty"`
	Region    string        `json:"region,omitempty"`
	Routes    []RouteResult `json:"routes"`
	Verdict   string        `json:"verdict"`
}

// Ping resolves the target, probes all four routes to it independently, and
// returns the comparison. It does not short-circuit: a route that answers does
// not stop the others from being measured, so a user sees the whole picture.
// Every step is bounded and the sockets and child ssh processes are closed
// before it returns (or on ctx cancellation).
func Ping(ctx context.Context, cfg PingConfig) (PingResult, error) {
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	if cfg.Count <= 0 {
		cfg.Count = 5
	}
	res := PingResult{Target: cfg.Target}
	tr := cfg.transport
	if tr == nil {
		tr = &sshCLI{sshCmd: cfg.sshCmd(), relay: cfg.Relay, target: cfg.Target, port: "22"}
	}
	dt, ok := tr.(DiagTransport)
	if !ok {
		return res, errors.New("tunn.sh: diagnostics are not supported on this transport")
	}
	p := &pinger{cfg: cfg, transport: tr, diagTrans: dt}
	return p.run(ctx, res)
}

func (cfg PingConfig) sshCmd() []string {
	if len(cfg.SSH) == 0 {
		return []string{"ssh"}
	}
	return cfg.SSH
}

type pinger struct {
	cfg       PingConfig
	transport RelayTransport
	diagTrans DiagTransport

	pc     net.PacketConn
	tr     *quic.Transport
	stunPC *stunConn
	stunCh chan datagram
	closed chan struct{}
}

func (p *pinger) run(ctx context.Context, res PingResult) (PingResult, error) {
	pc, err := p.bind()
	if err != nil {
		return res, fmt.Errorf("tunn.sh: %w", err)
	}
	p.pc = pc
	// The raw UDP socket goes straight to quic.Transport, so the transport
	// owns every read (native QUIC decode; the rest comes back through
	// ReadNonQUICPacket) and hands the same NAT mapping to STUN, the punch
	// spray and QUIC alike. Close the transport before the socket on exit.
	p.tr = &quic.Transport{Conn: pc}
	p.closed = make(chan struct{})
	defer func() {
		close(p.closed)
		_ = p.tr.Close()
		_ = pc.Close()
	}()
	p.stunCh = make(chan datagram, 32)
	p.stunPC = &stunConn{tr: p.tr, ch: p.stunCh, closed: p.closed}
	go p.readNonQUIC(ctx)

	class, srflx := p.gatherNAT(ctx)
	res.CallerNAT = class

	// Resolve gives the target's diagnostic metadata (NAT class, holding-edge
	// region, served stream kinds) and proves the caller may reach it. A
	// failure here (unknown, offline or denied) is the one hard error: nothing
	// else can be tried.
	info, err := p.diagTrans.Resolve(ctx)
	if err != nil {
		return res, err
	}
	res.NodeNAT = info.NAT
	res.Region = info.Region

	// An old node serves no diagnostic stream: report every route as
	// unsupported rather than feeding diag bytes into a shell or hanging.
	if !slices.Contains(info.Streams, proto.StreamDiag) {
		res.Routes = oldNodeRoutes()
		res.Verdict = verdict(res.Routes)
		return res, nil
	}

	res.Routes = []RouteResult{
		p.routeLAN(ctx, srflx),
		p.routeWAN(ctx, srflx, class, info),
		p.routePeer(ctx, srflx),
		p.routeCentral(ctx, info),
	}
	res.Verdict = verdict(res.Routes)
	return res, nil
}

// ── socket / STUN ────────────────────────────────────────────────────────────

func (p *pinger) bind() (net.PacketConn, error) {
	if p.cfg.newSocket != nil {
		return p.cfg.newSocket()
	}
	return net.ListenUDP("udp", &net.UDPAddr{})
}

// readNonQUIC drains the datagrams quic.Transport classifies as non-QUIC,
// forwarding STUN replies to the STUN client view; a punch pong needs no
// handling (the caller only needs the probes it sends out).
func (p *pinger) readNonQUIC(ctx context.Context) {
	buf := make([]byte, 65535)
	for {
		n, addr, err := p.tr.ReadNonQUICPacket(ctx, buf)
		if err != nil {
			return
		}
		if !stun.IsPacket(buf[:n]) {
			continue
		}
		b := make([]byte, n)
		copy(b, buf[:n])
		select {
		case p.stunCh <- datagram{data: b, addr: addr}:
		default:
		}
	}
}

// gatherNAT classifies the caller's NAT and, when its mapping is usable, returns
// its srflx candidate. A disabled or failing STUN returns a best-effort class
// and no srflx (the LAN route is unaffected).
func (p *pinger) gatherNAT(ctx context.Context) (string, *proto.Candidate) {
	primary := p.stunServer(p.cfg.StunPrimary, "TUNN_STUN")
	if disabledStun(primary) {
		return stun.NATDisabled, nil
	}
	paddr, err := net.ResolveUDPAddr("udp", primary)
	if err != nil {
		return stun.NATUnknown, nil
	}
	secondary := p.stunServer(p.cfg.StunSecondary, "TUNN_STUN_SECONDARY")
	var saddr *net.UDPAddr
	if !disabledStun(secondary) {
		saddr, _ = net.ResolveUDPAddr("udp", secondary)
	}
	sctx, cancel := context.WithTimeout(ctx, stunGatherTimeout)
	defer cancel()
	nat, err := stun.DetectNAT(sctx, p.stunPC, paddr, saddr)
	if err != nil {
		return stun.NATStunTimeout, nil
	}
	var srflx *proto.Candidate
	if nat.Mapped.IsValid() && nat.Class != stun.NATSymmetric {
		srflx = &proto.Candidate{Type: "srflx", Host: nat.Mapped.Addr().String(), Port: int(nat.Mapped.Port())}
	}
	return nat.Class, srflx
}

// stunServer resolves a STUN server: the explicit value, else the environment,
// else (primary) the relay host at :3478 — or "off" for a loopback relay — and
// (secondary) a public fallback. It mirrors the node's and `tunn dial`'s
// derivation so the ping shares their NAT view.
func (p *pinger) stunServer(explicit, env string) string {
	if explicit != "" {
		return explicit
	}
	if v := os.Getenv(env); v != "" {
		return v
	}
	if env == "TUNN_STUN_SECONDARY" {
		return "stun.cloudflare.com:3478"
	}
	host, _ := splitRelay(p.cfg.Relay)
	if host != "" && !isLoopbackHost(host) {
		return net.JoinHostPort(host, "3478")
	}
	return "off"
}

// callerCandidates is the set the caller offers the node and the relay: its
// srflx (when known) and its host addresses, all on the shared socket's port.
func (p *pinger) callerCandidates(srflx *proto.Candidate) []proto.Candidate {
	port := 0
	if ua, ok := p.pc.LocalAddr().(*net.UDPAddr); ok {
		port = ua.Port
	}
	var out []proto.Candidate
	if srflx != nil {
		out = append(out, *srflx)
	}
	for _, a := range netiface.List() {
		out = append(out, proto.Candidate{Type: "host", Host: a.IP.String(), Port: port})
	}
	return out
}

// ── routes ───────────────────────────────────────────────────────────────────

// routeLAN probes the node's host candidates: a direct QUIC link that needs no
// punching (both ends are on the same LAN), authorized by a fresh punch token.
func (p *pinger) routeLAN(ctx context.Context, srflx *proto.Candidate) RouteResult {
	r := RouteResult{Route: RouteLAN}
	pr, err := p.punch(ctx, srflx)
	if err != nil {
		return r.fail("punch: " + err.Error())
	}
	host := candidatesOfType(pr.cands, "host")
	if len(host) == 0 {
		return r.skip("no host candidates")
	}
	live, err := p.openDirect(ctx, orderCandidates(host), pr.token, pr.tlsx)
	if err != nil {
		return r.fail(failureText(err))
	}
	return p.finish(ctx, r, live, live.cand)
}

// routeWAN probes the node's srflx candidates through a UDP hole punch, but only
// when punching can work at all: a symmetric NAT on either side (or a missing
// mapping) makes the path unpunchable, and it reports why rather than burning a
// window on it.
func (p *pinger) routeWAN(ctx context.Context, srflx *proto.Candidate, callerClass string, info proto.ResolveInfo) RouteResult {
	r := RouteResult{Route: RouteWAN}
	switch {
	case callerClass == stun.NATSymmetric:
		return r.skip("caller symmetric NAT")
	case srflx == nil:
		return r.skip("no caller srflx")
	case info.NAT == stun.NATSymmetric:
		return r.skip("node symmetric NAT")
	}
	pr, err := p.punch(ctx, srflx)
	if err != nil {
		return r.fail("punch: " + err.Error())
	}
	wan := candidatesOfType(pr.cands, "srflx")
	if len(wan) == 0 {
		return r.skip("no node srflx")
	}
	p.spray(ctx, wan, pr.token, wanSprayWindow)
	live, err := p.openDirect(ctx, orderCandidates(wan), pr.token, pr.tlsx)
	if err != nil {
		return r.fail(failureText(err))
	}
	return p.finish(ctx, r, live, live.cand)
}

// routePeer probes the in-room Peer Relay: the relay offers the R nodes it
// picked (their candidates, host keys and one-time tokens), and the caller dials
// the top one with DirectFlagDiag, which R forwards to the target B so B routes
// the session to its diagnostic handler. The relay's data plane is never used
// for the session — it only spliced the two QUIC legs.
func (p *pinger) routePeer(ctx context.Context, srflx *proto.Candidate) RouteResult {
	r := RouteResult{Route: RoutePeer}
	resp, err := p.transport.Relay(ctx, proto.RelayReq{Version: 1, Candidates: p.callerCandidates(srflx)})
	if err != nil {
		return r.fail("relay: " + err.Error())
	}
	if !resp.OK || len(resp.Relays) == 0 {
		return r.skip("no peer relay available")
	}
	off := resp.Relays[0]
	pub, err := parseHostKey(off.HostKey)
	if err != nil || off.Token == "" {
		return r.fail("peer relay: bad offer")
	}
	tlsx := pinTLS(pub)
	p.spray(ctx, candidatesOfType(off.Candidates, "srflx"), off.Token, wanSprayWindow)
	live, err := p.openDirect(ctx, orderCandidates(off.Candidates), off.Token, tlsx)
	if err != nil {
		return r.fail(failureText(err))
	}
	return p.finish(ctx, r, live, "via "+off.Name)
}

// routeCentral probes the Central Relay: `ssh <relay> diag <target>` opens a
// StreamDiag to the node through the Fly relay's data plane, and the caller runs
// the same diagnostic protocol on it. A node too old for StreamDiag is refused
// by the relay with a reason on stderr, reported here as unsupported.
func (p *pinger) routeCentral(ctx context.Context, info proto.ResolveInfo) RouteResult {
	r := RouteResult{Route: RouteCentral}
	ds, err := p.diagTrans.DialDiag(ctx)
	if err != nil {
		return r.fail(err.Error())
	}
	live := &liveDiag{c: diag.NewConn(ds), close: ds.Close}
	detail := "relay"
	if info.Region != "" {
		detail = "region " + info.Region
	}
	return p.finish(ctx, r, live, detail)
}

// punched is one punch exchange's result: the node's candidates, the one-time
// token the caller must present on the direct leg, and the pinned node key.
type punched struct {
	cands []proto.Candidate
	token string
	tlsx  *tls.Config
}

// punch runs the relay-authenticated punch signaling for one direct route,
// minting a fresh one-time token (the node consumes a token per accepted direct
// session, so each route needs its own).
func (p *pinger) punch(ctx context.Context, srflx *proto.Candidate) (punched, error) {
	pch, err := p.transport.StartPunch(ctx)
	if err != nil {
		return punched{}, err
	}
	defer pch.Close()
	tok := newToken()
	resp, err := pch.Exchange(proto.PunchReq{Token: tok, Candidates: p.callerCandidates(srflx)})
	if err != nil {
		return punched{}, err
	}
	if !resp.OK {
		msg := resp.Error
		if msg == "" {
			msg = "punch refused"
		}
		return punched{}, errors.New(msg)
	}
	pub, err := parseHostKey(resp.HostKey)
	if err != nil {
		return punched{}, fmt.Errorf("punch host key: %w", err)
	}
	return punched{cands: resp.Candidates, token: tok, tlsx: pinTLS(pub)}, nil
}

// openDirect dials each candidate in order over QUIC, presents the one-time
// token with DirectFlagDiag, and returns the first session whose ack accepts the
// diagnostic stream. An unsupported peer stops the loop at once.
func (p *pinger) openDirect(ctx context.Context, cands []proto.Candidate, token string, tlsx *tls.Config) (*liveDiag, error) {
	if p.tr == nil || tlsx == nil {
		return nil, errors.New("no direct transport")
	}
	var lastErr error
	for _, c := range cands {
		live, err := p.dialCandidate(ctx, c, token, tlsx)
		if err == nil {
			return live, nil
		}
		lastErr = err
		if errors.Is(err, errUnsupported) {
			return nil, err
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no candidates")
	}
	return nil, lastErr
}

// dialCandidate opens one QUIC connection to a candidate, pins the node's host
// key, exchanges the rung-3 preface (which carries the token and DirectFlagDiag)
// and returns the diagnostic session.
func (p *pinger) dialCandidate(ctx context.Context, c proto.Candidate, token string, tlsx *tls.Config) (*liveDiag, error) {
	host := net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
	addr, err := net.ResolveUDPAddr("udp", host)
	if err != nil {
		return nil, err
	}
	dctx, cancel := context.WithTimeout(ctx, candidateDialTimeout)
	defer cancel()
	qconn, err := p.tr.Dial(dctx, addr, tlsx, &quic.Config{MaxIdleTimeout: 60 * time.Second, KeepAlivePeriod: 25 * time.Second})
	if err != nil {
		return nil, err
	}
	st, err := qconn.OpenStreamSync(ctx)
	if err != nil {
		_ = qconn.CloseWithError(0, "")
		return nil, err
	}
	_ = st.SetDeadline(time.Now().Add(prefaceTimeout))
	if err := proto.WriteDirectHello(st, token, proto.DirectFlagDiag); err != nil {
		_ = st.Close()
		_ = qconn.CloseWithError(0, "")
		return nil, err
	}
	flags, err := proto.ReadDirectAck(st)
	if err != nil {
		_ = st.Close()
		_ = qconn.CloseWithError(0, "")
		return nil, err
	}
	// On a peer-relay leg the ack carries the target B's own hello flags, so a
	// clear bit means B does not serve diagnostics (an old node). On a plain
	// direct leg the node echoes the request, so the bit is always set for a
	// current node (an old node rejects the v3 preface at the ack read above).
	if flags&proto.DirectFlagDiag == 0 {
		_ = st.Close()
		_ = qconn.CloseWithError(0, "")
		return nil, fmt.Errorf("%w: the node does not serve diagnostics", errUnsupported)
	}
	_ = st.SetDeadline(time.Time{})
	pipe := &quicPipe{st: st, conn: qconn}
	return &liveDiag{c: diag.NewConn(pipe), cand: host, close: pipe.Close, deadline: pipe.SetDeadline}, nil
}

// spray sends punch probes at cands for dur, so the caller's own NAT pinhole
// opens while the peer does the same — needed for a WAN or peer-relay candidate.
func (p *pinger) spray(ctx context.Context, cands []proto.Candidate, token string, dur time.Duration) {
	if p.pc == nil || len(cands) == 0 {
		return
	}
	var addrs []*net.UDPAddr
	for _, c := range cands {
		if a, err := net.ResolveUDPAddr("udp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port))); err == nil {
			addrs = append(addrs, a)
		}
	}
	if len(addrs) == 0 {
		return
	}
	pkt := proto.EncodePunchProbe(proto.PunchKindPing, token)
	go func() {
		fire := func() {
			for _, a := range addrs {
				_, _ = p.tr.WriteTo(pkt, a)
			}
		}
		fire()
		t := time.NewTicker(punchSprayInterval)
		defer t.Stop()
		deadline := time.NewTimer(dur)
		defer deadline.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-deadline.C:
				return
			case <-t.C:
				fire()
			}
		}
	}()
}

// ── session lifecycle ─────────────────────────────────────────────────────────

// finish runs the echo probes (and, with --bw, the throughput phases) on an open
// session, sets the route's outcome, and closes it.
func (p *pinger) finish(ctx context.Context, r RouteResult, live *liveDiag, detail string) RouteResult {
	defer func() { _ = live.close() }()
	if live.deadline != nil {
		budget := time.Duration(p.cfg.Count+2) * perProbeTimeout
		if p.cfg.Bw {
			budget += 2*bwPhase + 5*time.Second
		}
		_ = live.deadline(time.Now().Add(budget))
	}
	stats, err := pingLoop(live.c, p.cfg.Count)
	if err != nil {
		return r.fail(failureText(err))
	}
	r = r.ok(detail, stats)
	if p.cfg.Bw {
		r.UpMbs, r.DownMbs = bwBoth(live.c, bwPhase)
	}
	_ = live.c.Bye()
	return r
}

// liveDiag is one open diagnostic session on a route.
type liveDiag struct {
	c        *diag.Conn
	cand     string                // the winning candidate address, when direct
	close    func() error          // tear the session (and its transport) down
	deadline func(time.Time) error // bound the session, when supported
}

// pingLoop runs count echo probes and summarizes the round trips. A failure on
// the very first probe is the route's failure (nothing answered); a later
// failure is a lost sample.
func pingLoop(c *diag.Conn, count int) (diag.Stats, error) {
	var rtts []time.Duration
	lost := 0
	for i := 0; i < count; i++ {
		rtt, err := c.Ping(pingPayload)
		if err != nil {
			if i == 0 {
				return diag.Stats{}, err
			}
			lost++
			continue
		}
		rtts = append(rtts, rtt)
	}
	return diag.Summarize(rtts, lost), nil
}

// bwBoth measures upload then download throughput (MB/s) on an open session.
func bwBoth(c *diag.Conn, dur time.Duration) (float64, float64) {
	var up, down float64
	if res, err := c.BwUp(dur); err == nil {
		up = res.Rate() / 1e6
	}
	if res, err := c.BwDown(dur); err == nil {
		down = res.Rate() / 1e6
	}
	return up, down
}

// failureText turns a session error into a route detail: an unsupported peer is
// named plainly, everything else is its own message.
func failureText(err error) string {
	if errors.Is(err, errUnsupported) {
		return "unsupported (old node)"
	}
	return err.Error()
}

func (r RouteResult) skip(reason string) RouteResult {
	r.Status = StatusSkipped
	r.Detail = reason
	return r
}

func (r RouteResult) fail(reason string) RouteResult {
	r.Status = StatusFailed
	r.Detail = reason
	r.Error = reason
	return r
}

func (r RouteResult) ok(detail string, s diag.Stats) RouteResult {
	r.Status = StatusOK
	r.Detail = detail
	r.Count, r.Lost = s.Count, s.Lost
	r.MinMs = ms(s.Min)
	r.AvgMs = ms(s.Avg)
	r.P95Ms = ms(s.P95)
	return r
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000.0 }

// oldNodeRoutes is the comparison for a node whose client serves no diagnostic
// stream: every route is reported as unsupported, deterministically.
func oldNodeRoutes() []RouteResult {
	const reason = "unsupported (old node)"
	return []RouteResult{
		{Route: RouteLAN, Status: StatusSkipped, Detail: reason},
		{Route: RouteWAN, Status: StatusSkipped, Detail: reason},
		{Route: RoutePeer, Status: StatusSkipped, Detail: reason},
		{Route: RouteCentral, Status: StatusSkipped, Detail: reason},
	}
}

// verdict is the one-line conclusion: the fastest route that answered, compared
// against the Central Relay.
func verdict(routes []RouteResult) string {
	var fastest, central *RouteResult
	for i := range routes {
		rt := &routes[i]
		if rt.Route == RouteCentral {
			central = rt
		}
		if rt.Status != StatusOK {
			continue
		}
		if fastest == nil || rt.MinMs < fastest.MinMs {
			fastest = rt
		}
	}
	if fastest == nil {
		if central != nil && central.Status != StatusOK {
			return "no route: " + central.Detail
		}
		return "no route: nothing answered"
	}
	if central == nil || central.Status != StatusOK {
		return fmt.Sprintf("fastest: %s (%s; central relay %s)", fastest.Route, rttStr(fastest.MinMs), centralStatus(central))
	}
	if fastest.Route == RouteCentral {
		return fmt.Sprintf("fastest: central (%s)", rttStr(fastest.MinMs))
	}
	speedup := central.MinMs / maxFloat(fastest.MinMs, 0.001)
	return fmt.Sprintf("fastest: %s (%s vs central %s, %.1fx faster)", fastest.Route, rttStr(fastest.MinMs), rttStr(central.MinMs), speedup)
}

func centralStatus(central *RouteResult) string {
	if central == nil {
		return "unavailable"
	}
	if central.Detail != "" {
		return central.Detail
	}
	return central.Status
}

func rttStr(ms float64) string { return fmt.Sprintf("%.1fms", ms) }

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

// ── output ───────────────────────────────────────────────────────────────────

// WriteJSON prints the result as one JSON object on w.
func (r PingResult) WriteJSON(w io.Writer) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(b))
	return err
}

// WriteHuman prints an aligned route table and the verdict on w.
func (r PingResult) WriteHuman(w io.Writer) {
	head := "tunn ping " + r.Target
	var meta []string
	if r.CallerNAT != "" {
		meta = append(meta, "you "+r.CallerNAT)
	}
	if r.NodeNAT != "" {
		meta = append(meta, "node "+r.NodeNAT)
	}
	if r.Region != "" {
		meta = append(meta, "region "+r.Region)
	}
	if len(meta) > 0 {
		head += " · " + strings.Join(meta, " · ")
	}
	fmt.Fprintln(w, head)

	routeW, statusW, detailW := len("route"), len("status"), 0
	bw := false
	for _, rt := range r.Routes {
		routeW = max(routeW, len(rt.Route))
		statusW = max(statusW, len(rt.Status))
		detailW = max(detailW, len(rt.Detail))
		if rt.UpMbs > 0 || rt.DownMbs > 0 {
			bw = true
		}
	}
	fmt.Fprintln(w)
	header := fmt.Sprintf("%-*s  %-*s  %-*s  %-17s", routeW, "route", statusW, "status", detailW, "detail", "rtt min/avg/p95 ms")
	if bw {
		header += "   up/down MB/s"
	}
	fmt.Fprintln(w, strings.TrimRight(header, " "))
	for _, rt := range r.Routes {
		rtt := "-"
		if rt.Status == StatusOK {
			rtt = fmt.Sprintf("%.1f / %.1f / %.1f", rt.MinMs, rt.AvgMs, rt.P95Ms)
		}
		line := fmt.Sprintf("%-*s  %-*s  %-*s  %-17s", routeW, rt.Route, statusW, rt.Status, detailW, rt.Detail, rtt)
		if bw {
			throughput := "-"
			if rt.Status == StatusOK && (rt.UpMbs > 0 || rt.DownMbs > 0) {
				throughput = fmt.Sprintf("%.1f / %.1f", rt.UpMbs, rt.DownMbs)
			}
			line += "   " + throughput
		}
		fmt.Fprintln(w, strings.TrimRight(line, " "))
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, r.Verdict)
}
