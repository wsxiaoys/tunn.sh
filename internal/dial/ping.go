package dial

// This file implements `tunn ping`: an active, non-short-circuiting diagnostic
// that measures every route to a node — LAN direct (host candidates), WAN hole
// punch (srflx candidates), in-room Peer Relay (via an R the relay offers), and
// the Relay — and prints a side-by-side comparison and a verdict.
//
// `tunn dial` races those routes and aborts the losers, so it can never tell a
// user whether LAN/WAN/Peer Relay actually beat the Relay, or why a
// faster route failed. `tunn ping` runs each route independently on its own
// one-time punch token (the node consumes a token per accepted direct session,
// so a shared token could only ever admit one route) and reports RTT
// (min/avg/p95) and, with --bw, bounded upload/download throughput per route.
//
// The diagnostic protocol itself (echo pings and memory-only bandwidth phases)
// lives in internal/diag and is served identically over a direct QUIC leg
// (proto.DirectFlagDiag), a peer-relay leg spliced through R, and the relay
// (proto.StreamDiag) — so there is no route-specific diagnostic code.

import (
	"context"
	"crypto/ed25519"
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
	"sync"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/env"
	"tunn.sh/internal/netiface"
	"tunn.sh/internal/netwin"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

// Route names, as printed in the human table and in --json.
const (
	RouteLAN   = "direct-lan" // a host candidate (same LAN)
	RouteWAN   = "direct-wan" // an srflx candidate via UDP hole punching
	RoutePeer  = "peer-relay" // spliced through an in-room relay R
	RouteRelay = "relay"      // the central relay's data plane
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
	// TicketCachePath overrides the TLS session-ticket cache file ("" =
	// $TUNN_CACHE/tlstickets.json, falling back to $XDG_CACHE_HOME/tunn.sh or
	// ~/.cache/tunn.sh), shared with `tunn dial` so a ping warms the tickets a
	// later dial resumes. Tests set it to keep the cache isolated; production
	// leaves it empty. See ticketcache.go.
	TicketCachePath string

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
	// Detail names the winning endpoint (a candidate, "via <R>") for an ok
	// route, or the skip/failure reason otherwise.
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
	// ConnectMs is how long establishing the route's session took (dial +
	// preface), in milliseconds. It is 0/omitted for a route skipped before a
	// session was attempted, and set for every route that connected or failed
	// to connect, so a caller can attribute handshake latency separately from
	// the echo RTT.
	ConnectMs float64 `json:"connect_ms,omitempty"`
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
		cli := &sshCLI{sshCmd: cfg.sshCmd(), relay: cfg.Relay, target: cfg.Target, port: "22"}
		// The ping diagnostics reuse the persistent signal stream exactly as
		// `tunn dial` does, so consecutive pings share one warm proxy.
		cli.signalOK = signalEnabled()
		tr = cli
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
	// waiter signals a route's goroutine when the node's direct PunchPing
	// arrives on the shared socket, before the relay's PunchResp returns.
	waiter punchWaiter
	closed chan struct{}
	logMu  sync.Mutex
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

	class := ""
	var srflx *proto.Candidate
	var info proto.ResolveInfo
	var resolveErr error
	var wg sync.WaitGroup
	wg.Add(2)
	stunStart := time.Now()
	go func() {
		defer wg.Done()
		class, srflx = p.gatherNAT(ctx)
		p.dbg("stun: gathered in %s (nat=%s)", time.Since(stunStart).Round(time.Millisecond), class)
	}()
	resolveStart := time.Now()
	go func() {
		defer wg.Done()
		info, resolveErr = p.diagTrans.Resolve(ctx)
		p.dbg("resolve: answered in %s", time.Since(resolveStart).Round(time.Millisecond))
	}()
	wg.Wait()

	res.CallerNAT = class

	// Resolve gives the target's diagnostic metadata (NAT class, holding-edge
	// region, served stream kinds) and proves the caller may reach it. A
	// failure here (unknown, offline or denied) is the one hard error: nothing
	// else can be tried.
	if resolveErr != nil {
		return res, resolveErr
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

	// Establish the four routes concurrently — they are independent network
	// waits, and racing them keeps a stalled direct route from delaying a
	// working peer or relay. Measurement then runs serially (see
	// orchestrate) so RTT and --bw samples never contend on the shared socket.
	connects := []func(context.Context) routeAttempt{
		func(ctx context.Context) routeAttempt { return p.routeLAN(ctx, info) },
		func(ctx context.Context) routeAttempt { return p.routeWAN(ctx, srflx, class, info) },
		func(ctx context.Context) routeAttempt { return p.routePeer(ctx, srflx) },
		func(ctx context.Context) routeAttempt { return p.routeRelay(ctx) },
	}
	res.Routes = orchestrate(ctx, connects, p.measure)
	for _, rt := range res.Routes {
		p.dbg("route %s: connect=%.1fms status=%s%s", rt.Route, rt.ConnectMs, rt.Status, detailSuffix(rt.Detail))
	}
	res.Verdict = verdict(res.Routes)
	return res, nil
}

// detailSuffix renders a route detail as a log suffix, or "" when there is none.
func detailSuffix(detail string) string {
	if detail == "" {
		return ""
	}
	return " (" + detail + ")"
}

// orchestrate runs every route's connection attempt concurrently and waits for
// all of them to settle, then runs measurement serially in route order.
// Measurement is serial because the routes share the caller's single UDP socket
// and concurrent echo/--bw traffic would contend. Every session still open when
// orchestrate returns — a route left unmeasured after a ctx cancellation or an
// early exit — is closed, so nothing leaks. It is a package function (not a
// method) so a test can drive the connect/measure scheduling with its own
// measure.
func orchestrate(ctx context.Context, connects []func(context.Context) routeAttempt, measure func(routeAttempt) RouteResult) []RouteResult {
	attempts := make([]routeAttempt, len(connects))
	var wg sync.WaitGroup
	for i, c := range connects {
		wg.Add(1)
		go func(i int, c func(context.Context) routeAttempt) {
			defer wg.Done()
			attempts[i] = c(ctx)
		}(i, c)
	}
	wg.Wait()

	defer func() {
		for i := range attempts {
			if attempts[i].live != nil {
				_ = attempts[i].live.close()
				attempts[i].live = nil
			}
		}
	}()

	out := make([]RouteResult, 0, len(attempts))
	for i := range attempts {
		out = append(out, measure(attempts[i]))
		attempts[i].live = nil // measure closed the session
	}
	return out
}

// routeAttempt is the outcome of establishing one route's session, before any
// measurement: a live session (detail names its winning endpoint) or a resolved
// skip/failure carrying no session.
type routeAttempt struct {
	res    RouteResult // Route preset; Status/Detail/Error/ConnectMs for a skip/fail
	live   *liveDiag   // non-nil iff a session was established
	detail string      // winning endpoint for an ok session
}

func skippedAttempt(r RouteResult, reason string) routeAttempt {
	return routeAttempt{res: r.skip(reason)}
}

func failedAttempt(r RouteResult, reason string, start time.Time) routeAttempt {
	r = r.fail(reason)
	r.ConnectMs = ms(time.Since(start))
	return routeAttempt{res: r}
}

func connectedAttempt(r RouteResult, live *liveDiag, detail string, start time.Time) routeAttempt {
	r.ConnectMs = ms(time.Since(start))
	return routeAttempt{res: r, live: live, detail: detail}
}

// dbg logs a phase or per-route timing when TUNN_DEBUG is true (never on stdout).
func (p *pinger) dbg(format string, args ...any) {
	if env.Bool("TUNN_DEBUG", false) {
		p.logMu.Lock()
		fmt.Fprintf(p.cfg.Log, "tunn.sh: "+format+"\n", args...)
		p.logMu.Unlock()
	}
}

// ── socket / STUN ────────────────────────────────────────────────────────────

func (p *pinger) bind() (net.PacketConn, error) {
	if p.cfg.newSocket != nil {
		return p.cfg.newSocket()
	}
	pc, err := net.ListenUDP("udp", &net.UDPAddr{})
	if err != nil {
		return nil, err
	}
	netwin.TuneUDPBuffers(pc)
	return pc, nil
}

// readNonQUIC drains the datagrams quic.Transport classifies as non-QUIC,
// forwarding STUN replies to the STUN client view. A punch probe is the node's
// direct-path proof: it wakes the watcher registered for that token (so a route
// can dial without waiting for the relay's PunchResp) and, for a Ping, answers
// with a Pong so the node stops spraying early. An unregistered token is ignored
// (a scanner or a stale peer must not draw a reply).
func (p *pinger) readNonQUIC(ctx context.Context) {
	buf := make([]byte, 65535)
	for {
		n, addr, err := p.tr.ReadNonQUICPacket(ctx, buf)
		if err != nil {
			return
		}
		b := buf[:n]
		if proto.IsPunchProbe(b) {
			tok := proto.PunchToken(b)
			if tok == "" || !p.waiter.signalPunch(tok) {
				continue
			}
			if proto.PunchKind(b) == proto.PunchKindPing {
				_, _ = p.tr.WriteTo(proto.EncodePunchProbe(proto.PunchKindPong, tok), addr)
			}
			continue
		}
		if !stun.IsPacket(b) {
			continue
		}
		cb := make([]byte, n)
		copy(cb, b)
		select {
		case p.stunCh <- datagram{data: cb, addr: addr}:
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
	secondary := p.stunServer(p.cfg.StunSecondary, "TUNN_STUN_SECONDARY")
	paddr, saddr, err := resolveUDPPair(primary, secondary)
	if err != nil {
		return stun.NATUnknown, nil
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

// routeLAN connects the node's host candidates: a direct QUIC link that needs no
// punching (both ends are on the same LAN), authorized by a fresh punch token.
func (p *pinger) routeLAN(ctx context.Context, info proto.ResolveInfo) routeAttempt {
	r := RouteResult{Route: RouteLAN}
	// The node already told us its candidates: no host candidate means no LAN
	// path, so skip without burning a punch round and a dial timeout on it.
	if info.Candidates != nil && !hasCandidateType(info.Candidates, "host") {
		return skippedAttempt(r, "no host candidates")
	}
	start := time.Now()
	// A LAN probe is host-only: offering the caller's srflx here would make the
	// node spray WAN UDP probes for a route that never leaves the LAN.
	pr, err := p.punch(ctx, nil)
	if err != nil {
		return failedAttempt(r, "punch: "+err.Error(), start)
	}
	host := candidatesOfType(pr.cands, "host")
	if len(host) == 0 {
		return skippedAttempt(r, "no host candidates")
	}
	live, err := p.openDirect(ctx, orderCandidates(host), pr.token, pr.tlsx, lanDialTimeout)
	if err != nil {
		return failedAttempt(r, failureText(err), start)
	}
	return connectedAttempt(r, live, live.cand, start)
}

// routeWAN connects the node's srflx candidates through a UDP hole punch, but only
// when punching can work at all: a symmetric NAT on either side (or a missing
// mapping) makes the path unpunchable, and it reports why rather than burning a
// window on it.
//
// When Resolve already named the node's srflx candidates and host key, the punch
// is opened with a caller-minted token and the known srflx candidates are dialed
// as soon as the node's direct PunchPing arrives — which precedes the relay's
// PunchResp by the relay's round trip (see routeWANReady). Otherwise it falls
// back to the classic punch-then-dial order.
func (p *pinger) routeWAN(ctx context.Context, srflx *proto.Candidate, callerClass string, info proto.ResolveInfo) routeAttempt {
	r := RouteResult{Route: RouteWAN}
	switch {
	case callerClass == stun.NATSymmetric:
		return skippedAttempt(r, "caller symmetric NAT")
	case srflx == nil:
		return skippedAttempt(r, "no caller srflx")
	case info.NAT == stun.NATSymmetric:
		return skippedAttempt(r, "node symmetric NAT")
	}
	// The node already told us its candidates: no srflx means no WAN path, so
	// skip without burning a punch round and a dial timeout on it.
	if info.Candidates != nil && !hasCandidateType(info.Candidates, "srflx") {
		return skippedAttempt(r, "no node srflx")
	}
	start := time.Now()
	knownWAN := candidatesOfType(info.Candidates, "srflx")
	if pub, err := parseHostKey(info.HostKey); err == nil && len(knownWAN) > 0 {
		return p.routeWANReady(ctx, r, srflx, knownWAN, pub, start)
	}
	pr, err := p.punch(ctx, srflx)
	if err != nil {
		return failedAttempt(r, "punch: "+err.Error(), start)
	}
	wan := candidatesOfType(pr.cands, "srflx")
	if len(wan) == 0 {
		return skippedAttempt(r, "no node srflx")
	}
	p.spray(ctx, wan, pr.token, wanSprayWindow)
	live, err := p.openDirect(ctx, orderCandidates(wan), pr.token, pr.tlsx, candidateDialTimeout)
	if err != nil {
		return failedAttempt(r, failureText(err), start)
	}
	return connectedAttempt(r, live, live.cand, start)
}

// wanOutcome is one punch exchange's result, delivered asynchronously so the
// relay round trip overlaps the early dial.
type wanOutcome struct {
	pr  punched
	err error
}

// wanDial is one early WAN candidate dial's outcome.
type wanDial struct {
	live   *liveDiag
	detail string
	err    error
}

// routeWANReady dials the node's WAN candidates as soon as the punch path is
// provably open. It opens the punch with a caller-minted token, sprays the known
// srflx candidates at once (opening the caller's own NAT pinhole), then waits for
// the earliest of two signals: the node's direct PunchPing — proof both pinholes
// are open, so the dial starts with no QUIC Initial PTO loss — or the relay's
// PunchResp, the status-quo trigger. The PunchResp is still observed while the
// early dial runs: a failure or refusal aborts it, and fresh candidates it names
// are raced alongside the known ones, so a stale known candidate degrades to the
// fresh one with no failure.
func (p *pinger) routeWANReady(ctx context.Context, r RouteResult, srflx *proto.Candidate, knownWAN []proto.Candidate, knownPub ed25519.PublicKey, start time.Time) routeAttempt {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	tok := newToken()
	seen := p.watchPunch(tok)
	defer p.unwatchPunch(tok)

	respCh := make(chan wanOutcome, 1)
	go func() {
		pr, err := p.punchWithToken(ctx, tok, srflx)
		respCh <- wanOutcome{pr: pr, err: err}
	}()
	p.spray(ctx, knownWAN, tok, wanSprayWindow)

	ch := make(chan wanDial, 64)
	inflight := 0
	launch := func(cands []proto.Candidate, tlsx *tls.Config, allow0RTT bool) {
		for _, c := range orderCandidates(cands) {
			inflight++
			go func(c proto.Candidate) {
				live, err := p.dialCandidate(ctx, c, tok, tlsx, candidateDialTimeout, allow0RTT)
				ch <- wanDial{live: live, detail: net.JoinHostPort(c.Host, strconv.Itoa(c.Port)), err: err}
			}(c)
		}
	}

	// Gate the first dial on a direct signal: the node's PunchPing (best — both
	// pinholes are open) or, failing that, the relay's PunchResp.
	woke := false
	select {
	case <-seen:
		woke = true
		p.dbg("direct-wan: punch ping seen; dialing known srflx early")
		launch(knownWAN, p.directTLS(knownPub, tok, proto.DirectFlagDiag), true)
	case res := <-respCh:
		a, done := p.applyWANResp(r, res, launch, start)
		if done {
			return a
		}
	case <-ctx.Done():
		return failedAttempt(r, failureText(ctx.Err()), start)
	}

	// At least one wave is dialing now. Keep observing the relay response in
	// parallel: it may still add fresh candidates or abort the early dial.
	respDone := !woke
	var lastErr error
	for {
		select {
		case res := <-respCh:
			respDone = true
			a, done := p.applyWANResp(r, res, launch, start)
			if done {
				cancel()
				go drainWan(ch, inflight)
				return a
			}
		case d := <-ch:
			inflight--
			if d.err == nil {
				cancel()
				go drainWan(ch, inflight)
				return connectedAttempt(r, d.live, d.detail, start)
			}
			if errors.Is(d.err, errUnsupported) {
				cancel()
				go drainWan(ch, inflight)
				return failedAttempt(r, failureText(d.err), start)
			}
			lastErr = d.err
			if inflight == 0 && respDone {
				if lastErr == nil {
					lastErr = errors.New("no candidates")
				}
				return failedAttempt(r, failureText(lastErr), start)
			}
		case <-ctx.Done():
			cancel()
			go drainWan(ch, inflight)
			return failedAttempt(r, failureText(ctx.Err()), start)
		}
	}
}

// applyWANResp folds one punch outcome into an early WAN race: a failed or
// refused punch ends the race with its error, and fresh srflx candidates are
// launched alongside the known ones. It returns done=true when the race must end
// now.
func (p *pinger) applyWANResp(r RouteResult, res wanOutcome, launch func([]proto.Candidate, *tls.Config, bool), start time.Time) (routeAttempt, bool) {
	if res.err != nil {
		return failedAttempt(r, "punch: "+res.err.Error(), start), true
	}
	wan := candidatesOfType(res.pr.cands, "srflx")
	if len(wan) == 0 {
		return skippedAttempt(r, "no node srflx"), true
	}
	launch(wan, res.pr.tlsx, false)
	return routeAttempt{}, false
}

// drainWan reads the n still-in-flight early-dial results after the race is
// decided, closing any session that arrived too late to win so nothing leaks.
func drainWan(ch <-chan wanDial, n int) {
	for i := 0; i < n; i++ {
		if d := <-ch; d.live != nil {
			_ = d.live.close()
		}
	}
}

// routePeer connects the in-room Peer Relay: the relay offers the R nodes it
// picked (their candidates, host keys and one-time tokens), and the caller dials
// them with DirectFlagDiag, which R forwards to the target B so B routes the
// session to its diagnostic handler. The relay's data plane is never used for
// the session — it only spliced the two QUIC legs. Up to maxPeerRelays offers
// are raced together with every candidate of each, so an offer whose private
// host candidates are unreachable cannot delay the one whose srflx answers.
func (p *pinger) routePeer(ctx context.Context, srflx *proto.Candidate) routeAttempt {
	r := RouteResult{Route: RoutePeer}
	start := time.Now()
	resp, err := p.transport.Relay(ctx, proto.RelayReq{Version: 1, Candidates: p.callerCandidates(srflx)})
	if err != nil {
		return failedAttempt(r, "relay: "+err.Error(), start)
	}
	if !resp.OK || len(resp.Relays) == 0 {
		return skippedAttempt(r, "no peer relay available")
	}
	offers := resp.Relays
	if len(offers) > maxPeerRelays {
		offers = offers[:maxPeerRelays]
	}
	var targets []dialTarget
	for _, off := range offers {
		pub, err := parseHostKey(off.HostKey)
		if err != nil || off.Token == "" {
			continue
		}
		tlsx := pinTLS(pub)
		p.spray(ctx, candidatesOfType(off.Candidates, "srflx"), off.Token, wanSprayWindow)
		for _, c := range orderCandidates(off.Candidates) {
			targets = append(targets, dialTarget{
				cand: c, token: off.Token, tlsx: tlsx,
				detail: "via " + off.Name, timeout: candidateDialTimeout,
			})
		}
	}
	if len(targets) == 0 {
		return failedAttempt(r, "peer relay: bad offer", start)
	}
	live, detail, err := p.raceCandidates(ctx, targets)
	if err != nil {
		return failedAttempt(r, failureText(err), start)
	}
	return connectedAttempt(r, live, detail, start)
}

// routeRelay connects the Relay: `ssh <relay> diag <target>` opens a
// StreamDiag to the node through the relay's data plane, and the caller runs
// the same diagnostic protocol on it. A node too old for StreamDiag is refused
// by the relay with a reason on stderr, reported here as unsupported.
func (p *pinger) routeRelay(ctx context.Context) routeAttempt {
	r := RouteResult{Route: RouteRelay}
	start := time.Now()
	ds, err := p.diagTrans.DialDiag(ctx)
	if err != nil {
		return failedAttempt(r, err.Error(), start)
	}
	// The relay's stderr carries the reason a stalled session ends (an old
	// node, a relay refusal), so keep it reachable for measurement to surface.
	live := &liveDiag{c: diag.NewConn(ds), close: ds.Close, reason: ds.Reason}
	return connectedAttempt(r, live, "relay", start)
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
	return p.punchWithToken(ctx, newToken(), srflx)
}

// punchWithToken runs the punch signaling with a caller-supplied one-time token,
// so the caller can register its direct-path watcher and spray its probes at the
// known candidates before the relay's PunchResp returns.
func (p *pinger) punchWithToken(ctx context.Context, tok string, srflx *proto.Candidate) (punched, error) {
	pch, err := p.transport.StartPunch(ctx)
	if err != nil {
		return punched{}, err
	}
	defer pch.Close()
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
	return punched{cands: resp.Candidates, token: tok, tlsx: p.directTLS(pub, tok, proto.DirectFlagDiag)}, nil
}

// openDirect races every candidate to the node concurrently over QUIC,
// presenting the one-time token with DirectFlagDiag, and returns the first
// session whose ack accepts the diagnostic stream. Racing (rather than dialing
// in order) is what keeps an unreachable candidate from stalling the route: a
// LAN host that never answers no longer costs the next candidate a full dial
// timeout.
func (p *pinger) openDirect(ctx context.Context, cands []proto.Candidate, token string, tlsx *tls.Config, timeout time.Duration) (*liveDiag, error) {
	targets := make([]dialTarget, 0, len(cands))
	for _, c := range cands {
		targets = append(targets, dialTarget{
			cand: c, token: token, tlsx: tlsx,
			detail: net.JoinHostPort(c.Host, strconv.Itoa(c.Port)), timeout: timeout,
		})
	}
	live, _, err := p.raceCandidates(ctx, targets)
	return live, err
}

// dialTarget is one candidate to race: where to dial, the one-time token and
// pinned TLS config to present, the detail an ok session reports, and the
// per-candidate dial timeout.
type dialTarget struct {
	cand    proto.Candidate
	token   string
	tlsx    *tls.Config
	detail  string
	timeout time.Duration
}

// raceResult is one raced dial's outcome.
type raceResult struct {
	live   *liveDiag
	detail string
	err    error
}

// raceCandidates dials every target concurrently and returns the first ready
// session. On a win (or an unsupported peer) it cancels the remaining dials and
// drains their results, closing any late-arriving loser session so a race never
// leaks a connection. errUnsupported from any candidate is surfaced as-is: a
// peer that rejects DirectFlagDiag rejects it on every candidate.
func (p *pinger) raceCandidates(ctx context.Context, targets []dialTarget) (*liveDiag, string, error) {
	if p.tr == nil {
		return nil, "", errors.New("no direct transport")
	}
	if len(targets) == 0 {
		return nil, "", errors.New("no candidates")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan raceResult, len(targets))
	for _, tg := range targets {
		go func(tg dialTarget) {
			live, err := p.dialCandidate(ctx, tg.cand, tg.token, tg.tlsx, tg.timeout, false)
			ch <- raceResult{live: live, detail: tg.detail, err: err}
		}(tg)
	}
	var lastErr error
	for i := 0; i < len(targets); i++ {
		r := <-ch
		if r.err == nil {
			cancel()
			drainRaces(ch, len(targets)-i-1)
			return r.live, r.detail, nil
		}
		if errors.Is(r.err, errUnsupported) {
			cancel()
			drainRaces(ch, len(targets)-i-1)
			return nil, "", r.err
		}
		lastErr = r.err
	}
	if lastErr == nil {
		lastErr = errors.New("no candidates")
	}
	return nil, "", lastErr
}

// drainRaces reads the n still-in-flight results after a winner is chosen,
// closing any session that arrived too late to win so it does not leak.
func drainRaces(ch <-chan raceResult, n int) {
	for i := 0; i < n; i++ {
		if r := <-ch; r.live != nil {
			_ = r.live.close()
		}
	}
}

// dialQUIC opens one QUIC connection to a direction candidate. When allow0RTT
// is true AND tlsx carries a client session cache (see directTLS) it uses
// DialEarly so a cached ticket resumes in 0-RTT; unverified candidates (such as
// LAN host addresses in routeLAN) pass allow0RTT=false so an unreachable IP
// cannot falsely "connect" before any server packet arrives. Plain Dial still
// mints and saves the session ticket via ClientSessionCache on success.
func (p *pinger) dialQUIC(ctx context.Context, addr net.Addr, tlsx *tls.Config, qc *quic.Config, allow0RTT bool) (*quic.Conn, error) {
	if allow0RTT && tlsx.ClientSessionCache != nil {
		return p.tr.DialEarly(ctx, addr, tlsx, qc)
	}
	return p.tr.Dial(ctx, addr, tlsx, qc)
}

// directTLS builds the direct-dial TLS config for a node whose ed25519 host key
// is hostPub, attaching the host-key-bound session-ticket cache shared with
// `tunn dial` when 0-RTT is enabled. Peer-relay legs keep pinTLS (no cache):
// only rung 3 (tunn-direct/3) can resume.
func (p *pinger) directTLS(hostPub ed25519.PublicKey, token string, flags byte) *tls.Config {
	return pinTLSDirectCached(hostPub, token, flags, p.ticketCacheFor(hostPub))
}

// dialCandidate opens one QUIC connection to a candidate, pins the node's host
// key, exchanges the rung-3 preface (which carries the token and DirectFlagDiag)
// and returns the diagnostic session.
func (p *pinger) dialCandidate(ctx context.Context, c proto.Candidate, token string, tlsx *tls.Config, timeout time.Duration, allow0RTT bool) (*liveDiag, error) {
	if p.tr == nil || tlsx == nil {
		return nil, errors.New("no direct transport")
	}
	host := net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
	addr, err := net.ResolveUDPAddr("udp", host)
	if err != nil {
		return nil, err
	}
	dctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	qconn, err := p.dialQUIC(dctx, addr, tlsx, quicConfig(), allow0RTT)
	if err != nil {
		return nil, err
	}
	// If another candidate wins and cancels ctx while this one is blocked in
	// the preface (WriteDirectHello / ReadDirectAck), close qconn immediately
	// so drainRaces does not wait out prefaceTimeout.
	stopCancel := context.AfterFunc(ctx, func() { _ = qconn.CloseWithError(0, "") })
	if directRung3(qconn, tlsx) {
		// Rung 3: the TLS handshake carried the token and DirectFlagDiag, so
		// the node already routed the stream to its diagnostic handler; open it
		// and hand it back with no preface and no ack. A rejected 0-RTT attempt
		// falls back to the 1-RTT connection (see openDirectRung3).
		var pipe *quicPipe
		qconn, pipe, err = openDirectRung3(ctx, qconn, allow0RTT && tlsx.ClientSessionCache != nil)
		if err != nil {
			stopCancel()
			_ = qconn.CloseWithError(0, "")
			return nil, err
		}
		if !stopCancel() {
			_ = pipe.Close()
			return nil, ctx.Err()
		}
		return &liveDiag{c: diag.NewConn(pipe), cand: host, close: pipe.Close, deadline: pipe.SetDeadline}, nil
	}
	st, err := qconn.OpenStreamSync(ctx)
	if err != nil {
		stopCancel()
		_ = qconn.CloseWithError(0, "")
		return nil, err
	}
	_ = st.SetDeadline(time.Now().Add(prefaceTimeout))
	if err := proto.WriteDirectHello(st, token, proto.DirectFlagDiag); err != nil {
		stopCancel()
		_ = st.Close()
		_ = qconn.CloseWithError(0, "")
		return nil, err
	}
	flags, err := proto.ReadDirectAck(st)
	if err != nil {
		stopCancel()
		_ = st.Close()
		_ = qconn.CloseWithError(0, "")
		return nil, err
	}
	// On a peer-relay leg the ack carries the target B's own hello flags, so a
	// clear bit means B does not serve diagnostics (an old node). On a plain
	// direct leg the node echoes the request, so the bit is always set for a
	// current node (an old node rejects the v3 preface at the ack read above).
	if flags&proto.DirectFlagDiag == 0 {
		stopCancel()
		_ = st.Close()
		_ = qconn.CloseWithError(0, "")
		return nil, fmt.Errorf("%w: the node does not serve diagnostics", errUnsupported)
	}
	if !stopCancel() {
		_ = st.Close()
		_ = qconn.CloseWithError(0, "")
		return nil, ctx.Err()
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

// measure runs the echo probes (and, with --bw, the throughput phases) on an
// established session, sets the route's outcome, and closes it. A route that
// never connected is returned as its connect-phase skip/failure unchanged.
func (p *pinger) measure(a routeAttempt) RouteResult {
	if a.live == nil {
		return a.res
	}
	live := a.live
	defer func() { _ = live.close() }()

	budget := time.Duration(p.cfg.Count+2) * perProbeTimeout
	if p.cfg.Bw {
		budget += 2*bwPhase + 5*time.Second
	}
	if live.deadline != nil {
		_ = live.deadline(time.Now().Add(budget))
	} else {
		// No settable deadline on this session (the relay's ssh child):
		// bound it here so a stalled child cannot hang past the budget, up to
		// the server's own diagTimeout.
		t := time.AfterFunc(budget, func() { _ = live.close() })
		defer t.Stop()
	}

	stats, err := pingLoop(live.c, p.cfg.Count)
	if err != nil {
		// Prefer the transport's own reason (the relay's stderr) over a bare
		// EOF: it names an old node or a relay refusal.
		if live.reason != nil {
			if reason := live.reason(); reason != "" {
				return a.res.fail(reason)
			}
		}
		return a.res.fail(failureText(err))
	}
	r := a.res.ok(a.detail, stats)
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
	reason   func() string         // transport diagnostic once ended, when known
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
		{Route: RouteRelay, Status: StatusSkipped, Detail: reason},
	}
}

// verdict is the one-line conclusion: the fastest route that answered, compared
// against the Relay.
func verdict(routes []RouteResult) string {
	var fastest, relay *RouteResult
	for i := range routes {
		rt := &routes[i]
		if rt.Route == RouteRelay {
			relay = rt
		}
		if rt.Status != StatusOK {
			continue
		}
		if fastest == nil || rt.MinMs < fastest.MinMs {
			fastest = rt
		}
	}
	if fastest == nil {
		if relay != nil && relay.Status != StatusOK {
			return "no route: " + relay.Detail
		}
		return "no route: nothing answered"
	}
	if relay == nil || relay.Status != StatusOK {
		return fmt.Sprintf("fastest: %s (%s; relay %s)", fastest.Route, rttStr(fastest.MinMs), relayStatus(relay))
	}
	if fastest.Route == RouteRelay {
		return fmt.Sprintf("fastest: relay (%s)", rttStr(fastest.MinMs))
	}
	speedup := relay.MinMs / maxFloat(fastest.MinMs, 0.001)
	return fmt.Sprintf("fastest: %s (%s vs relay %s, %.1fx faster)", fastest.Route, rttStr(fastest.MinMs), rttStr(relay.MinMs), speedup)
}

func relayStatus(relay *RouteResult) string {
	if relay == nil {
		return "unavailable"
	}
	if relay.Detail != "" {
		return relay.Detail
	}
	return relay.Status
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
