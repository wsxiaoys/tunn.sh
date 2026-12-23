// Package ping implements `tunn ping`: an active, non-short-circuiting
// diagnostic that measures every route to a node — LAN direct (host
// candidates), WAN hole punch (srflx candidates), in-room Peer Relay (via an R
// the relay offers), and the Relay — and prints a side-by-side comparison and a
// verdict.
//
// `tunn dial` races those routes and aborts the losers, so it can never tell a
// user whether LAN/WAN/Peer Relay actually beat the Relay, or why a faster
// route failed. `tunn ping` runs each route independently on its own one-time
// punch token (the node consumes a token per accepted direct session, so a
// shared token could only ever admit one route) and reports RTT (min/avg/p95)
// and, with --bw, bounded upload/download throughput per route.
//
// The diagnostic protocol itself (echo pings and memory-only bandwidth phases)
// lives in internal/diag and is served identically over a direct QUIC leg
// (link.DirectFlagDiag), a peer-relay leg spliced through R, and the relay
// (proto.StreamDiag) — so there is no route-specific diagnostic code.
package ping

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"sync"
	"syscall"
	"time"

	"tunn.sh/internal/device"
	"tunn.sh/internal/diag"
	"tunn.sh/internal/env"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/stun"
)

// DiagTransport is the optional relay-side capability the diagnostic runner
// (`tunn ping`) needs beyond link.RelayTransport: a per-node metadata lookup
// and the central-relay diagnostic stream. Both the desktop dialcli.Transport
// and the embedded relayssh.RelayClient implement it, so `tunn ping` works
// wherever `tunn dial` does; a link.RelayTransport that does not is reported as
// "diagnostics unavailable".
type DiagTransport interface {
	// Resolve asks the relay for the target's direct candidates, host key and
	// diagnostic metadata (NAT class, holding-edge region, served stream
	// kinds) — one `resolve <target>` line on the relay-authenticated path.
	Resolve(ctx context.Context) (proto.ResolveInfo, error)
	// DialDiag opens the relay diagnostic stream (`ssh <relay> diag <target>`)
	// and returns once the session has started; the caller then speaks the
	// internal/diag protocol over it (echo pings and bounded bandwidth phases).
	DialDiag(ctx context.Context) (diag.Stream, error)
}

// Route names, as printed in the human table and in --json.
// RouteLAN intentionally uses "direct-lan" (distinct from `tunn dial`'s live
// Route.Kind "direct") so the four-route diagnostic table explicitly contrasts
// LAN direct with WAN hole-punching ("direct-wan").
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
	// perProbeTimeout bounds each echo probe once a session is open.
	perProbeTimeout = 3 * time.Second
)

// errUnsupported is the outcome when a route's peer cannot serve the diagnostic
// stream (an old node or an old relay): reported as "unsupported (old node)"
// rather than a bare timeout, and it stops the route's candidate loop at once.
var errUnsupported = errors.New("unsupported (old node)")

// PingConfig configures one `tunn ping` run.
type PingConfig struct {
	Relay            string          // relay ssh host (or host:port): "tunn.sh"
	Target           string          // the node as the user named it: "gpu" or "gpu.tunn"
	Cache            link.CacheStore // optional TLS session-ticket cache store (nil disables)
	CacheDir         string          // optional cache directory fallback when Cache is nil
	StunPrimary      string          // STUN mapping server (TUNN_STUN); "" derives, "off" disables
	StunSecondary    string          // second STUN server for symmetric-NAT detection
	Count            int             // echo probes per route (default 5)
	Bw               bool            // also measure bounded upload/download throughput
	DisablePeerRelay bool            // skip the in-room peer-relay route (also set when TUNN_PEER_RELAY=false)
	Debug            bool            // enable diagnostic logging on Log (in addition to TUNN_DEBUG and dial.SetDebug)
	Log              io.Writer

	// Transport provides the relay-side transport (required). Desktop callers
	// pass internal/device/cli.NewTransport(...); embedded callers pass
	// internal/device/relayssh.NewRelayClient(...).
	Transport link.RelayTransport
	// SocketControl, when non-nil, is applied to the caller's UDP socket before
	// binding (e.g. mobile VPN socket protection via Android VpnService.protect
	// or Darwin IP_BOUND_IF).
	SocketControl func(network, address string, c syscall.RawConn) error
	// NewSocket optionally overrides the caller's UDP socket (test seam).
	NewSocket func() (net.PacketConn, error)
	// HasPublicV6 optionally overrides netiface.HasRoutedPublicIPv6 (test seam).
	HasPublicV6 func() bool
	// hasLocalV6 overrides local IPv6 availability for ULA/link-local candidate filtering (internal test seam).
	hasLocalV6 func() bool
	// netMonitor optionally overrides device.NetMonitor() for NAT cache fingerprinting (internal test seam).
	netMonitor link.NetMonitor
}

// RouteResult is one route's outcome.
type RouteResult struct {
	Route  string `json:"route"`
	Amp    bool   `json:"amp,omitempty"`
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
	res := PingResult{Target: cfg.Target}
	p, err := newPinger(cfg)
	if err != nil {
		return res, err
	}
	return p.run(ctx, res)
}

func newPinger(cfg PingConfig) (*pinger, error) {
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	if cfg.Count <= 0 {
		cfg.Count = 5
	}
	if !cfg.DisablePeerRelay && !env.Bool("TUNN_PEER_RELAY", true) {
		cfg.DisablePeerRelay = true
	}
	tr := cfg.Transport
	if tr == nil {
		return nil, errors.New("tunn.sh: Transport is required")
	}
	dt, ok := tr.(DiagTransport)
	if !ok {
		return nil, errors.New("tunn.sh: diagnostics are not supported on this transport")
	}
	stunPrimary := cfg.StunPrimary
	if stunPrimary == "" {
		stunPrimary = os.Getenv(stun.EnvPrimary)
	}
	stunSecondary := cfg.StunSecondary
	if stunSecondary == "" {
		stunSecondary = os.Getenv(stun.EnvSecondary)
	}
	cache := cfg.Cache
	if cache == nil && cfg.CacheDir != "" {
		cache = device.NewFileStore(cfg.CacheDir)
	}
	netMon := cfg.netMonitor
	if netMon == nil {
		netMon = device.NetMonitor()
	}
	return &pinger{
		cfg:       cfg,
		transport: tr,
		diagTrans: dt,
		prober: dial.NewProber(dial.ProberConfig{
			Relay:           cfg.Relay,
			StunPrimary:     stunPrimary,
			StunSecondary:   stunSecondary,
			Cache:           cache,
			NetMonitor:      netMon,
			Disable0RTT:     !env.Bool("TUNN_0RTT", true),
			DisableNATCache: !env.Bool("TUNN_NAT_CACHE", true),
			ListenUDP:       device.ListenUDPWithControl(cfg.SocketControl),
			SocketControl:   cfg.SocketControl,
			NewSocket:       cfg.NewSocket,
			HasPublicV6:     cfg.HasPublicV6,
			HasLocalV6:      cfg.hasLocalV6,
		}),
	}, nil
}

type pinger struct {
	cfg       PingConfig
	transport link.RelayTransport
	diagTrans DiagTransport
	prober    *dial.Prober

	srflx6            *link.Candidate
	logMu             sync.Mutex
	dialCandidateFn   func(ctx context.Context, tg dial.ProbeTarget, detail string) (*liveDiag, error)
	watchPunchFn      func(tok string) <-chan net.Addr
	unwatchPunchFn    func(tok string)
	hasCachedTicketFn func(hostKey string) bool
	sprayFn           func(ctx context.Context, cands []link.Candidate, token string, window time.Duration)
}

func (p *pinger) run(ctx context.Context, res PingResult) (PingResult, error) {
	if err := p.prober.Init(ctx); err != nil {
		return res, fmt.Errorf("tunn.sh: %w", err)
	}
	defer p.prober.Close()

	class := ""
	var srflx *link.Candidate
	var info proto.ResolveInfo
	var resolveErr error
	var wg sync.WaitGroup
	wg.Add(2)
	stunStart := time.Now()
	go func() {
		defer wg.Done()
		var s6 *link.Candidate
		class, srflx, s6 = p.prober.GatherNAT(ctx)
		p.srflx6 = s6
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

// orchestrate runs every route's connection attempt concurrently and measures
// each route the moment its connect settles, holding a single mutex so
// measurement never overlaps: the routes share the caller's one UDP socket and
// concurrent echo/--bw traffic would contend, so measurement stays serial.
//
// Measuring each route as soon as it connects — rather than waiting for every
// connect to settle first — is what keeps an established tunn-direct/3
// diagnostic session alive while an unrelated slow route is still connecting.
// A rung-3 session writes nothing on the wire until its first probe, so a fast
// direct route (tunn-direct/3) held idle behind a slow route (peer-relay
// usually takes >5s to time out) sits silent past the node's
// directPrefaceTimeout, and the node closes the healthy session as idle before
// it is ever measured. Measuring immediately keeps that silent window beneath
// the node's deadline.
//
// A route's ConnectMs is stamped inside its connect function (see
// connectedAttempt), so it never includes measurement or mutex-wait time.
// Results are returned in canonical route order (connects[i] -> out[i]).
// Every session is closed before orchestrate returns: measure closes the
// session it measured (it owns that), and a connect that produced no live
// session carries none. It is a package function (not a method) so a test can
// drive the connect/measure scheduling with its own measure.
func orchestrate(ctx context.Context, connects []func(context.Context) routeAttempt, measure func(context.Context, routeAttempt) RouteResult) []RouteResult {
	out := make([]RouteResult, len(connects))
	var wg sync.WaitGroup
	var measureMu sync.Mutex
	for i, c := range connects {
		wg.Add(1)
		go func(i int, c func(context.Context) routeAttempt) {
			defer wg.Done()
			a := c(ctx)
			measureMu.Lock()
			defer measureMu.Unlock()
			out[i] = measure(ctx, a)
		}(i, c)
	}
	wg.Wait()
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

// dbg logs a phase or per-route timing when PingConfig.Debug, TUNN_DEBUG, or
// dial.DebugEnabled() is true (never on stdout).
func (p *pinger) dbg(format string, args ...any) {
	if !p.cfg.Debug && !dial.DebugEnabled() && !env.Bool("TUNN_DEBUG", false) {
		return
	}
	p.logMu.Lock()
	fmt.Fprintf(p.cfg.Log, "tunn.sh: "+format+"\n", args...)
	p.logMu.Unlock()
}
