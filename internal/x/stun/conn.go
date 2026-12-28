package stun

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/x/netiface"
)

// PacketConn is the datagram socket a STUN exchange runs over: the subset of
// net.PacketConn that Serve, Bind and DetectNAT use. A real *net.UDPConn
// satisfies it directly; rung 2's single UDP socket can satisfy it with a
// demultiplexed view, so the puncher's socket is the same one STUN gathers on
// and QUIC later binds to (the direct-connect PRD's "interface point").
type PacketConn interface {
	WriteTo(p []byte, addr net.Addr) (int, error)
	ReadFrom(p []byte) (n int, addr net.Addr, err error)
	SetReadDeadline(t time.Time) error
}

const (
	// maxDatagram is the receive buffer size. A STUN Binding Request is 20
	// bytes; anything larger than one MTU is not STUN and is ignored after its
	// header anyway.
	maxDatagram = 1500
	// defaultBindTimeout bounds one Binding exchange (request to response).
	// Short, because a srflx gather sits on the connect path.
	defaultBindTimeout = 500 * time.Millisecond
	// defaultBindRetries is how many times a Binding Request is sent before
	// giving up, so a single dropped datagram does not fail the gather.
	defaultBindRetries = 3
	// readPollInterval bounds how long the shared dual-STUN reader blocks in one
	// ReadFrom, so it can observe the stop flag between polls even on a
	// PacketConn that ignores a past read deadline.
	readPollInterval = 25 * time.Millisecond
	// defaultConsensusGrace bounds how long bindLegs waits for remaining slow
	// legs once a provisional multi-leg verdict exists (e.g. two legs with
	// different IPs needing a 3rd leg to distinguish split-exit vs cone/symmetric,
	// or two agreeing secondaries waiting briefly for leg 0).
	defaultConsensusGrace = 100 * time.Millisecond
	// defaultServeRate and defaultServeBurst bound the global UDP packet rate
	// Serve processes (packets per second and burst capacity). A single global
	// bucket avoids per-IP state that spoofed UDP source addresses could exhaust.
	defaultServeRate  = 500
	defaultServeBurst = 1000
)

// serveConfig is the rate-limit and clock policy Serve uses; the unexported
// type lets tests inject a smaller budget and a deterministic clock.
type serveConfig struct {
	rate     float64
	burst    int
	now      func() time.Time
	onPacket func(result string)
}

var defaultServeConfig = serveConfig{
	rate:  defaultServeRate,
	burst: defaultServeBurst,
}

// tokenBucket is a minimal single-goroutine token bucket with zero heap
// allocations on allow. It is not safe for concurrent use.
type tokenBucket struct {
	rate   float64
	burst  float64
	tokens float64
	last   time.Time
}

func newTokenBucket(rate float64, burst int, now time.Time) tokenBucket {
	b := float64(burst)
	if b < 0 {
		b = 0
	}
	return tokenBucket{
		rate:   rate,
		burst:  b,
		tokens: b,
		last:   now,
	}
}

func (b *tokenBucket) allow(now time.Time) bool {
	if elapsed := now.Sub(b.last); elapsed > 0 {
		if b.rate > 0 {
			b.tokens += elapsed.Seconds() * b.rate
			if b.tokens > b.burst {
				b.tokens = b.burst
			}
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// defaultClient is the timeout/retry policy Bind and DetectNAT use; the
// unexported client type lets tests drive a shorter one without a race on a
// package-level variable.
var defaultClient = client{timeout: defaultBindTimeout, retries: defaultBindRetries}

// ListenAndServe binds a UDP STUN server on addr and serves until ctx is
// canceled. A standalone convenience for tests and simple deployments; the
// tunn.sh server binds the socket itself so it can report the real address.
func ListenAndServe(ctx context.Context, addr string) error {
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		return err
	}
	defer pc.Close()
	return Serve(ctx, pc)
}

// Serve answers Binding Requests arriving on pc with a Binding Success Response
// carrying XOR-MAPPED-ADDRESS, the peer address the request came from, until
// ctx is canceled (then it returns nil) or the socket fails. It enforces a
// global UDP rate limit (500 packets/sec, burst 1000) across all incoming
// datagrams before decoding and silently drops excess packets. It never panics
// on hostile input: any datagram that is not a well-formed Binding Request —
// malformed, truncated, wrong cookie, another STUN type, or TURN data sharing
// the socket (see IsPacket) — is ignored, and a write failure on one datagram
// does not stop the server.
//
// Callers that want the socket closed on shutdown should cancel ctx and/or
// close pc; Serve returns nil once the read unblocks.
func Serve(ctx context.Context, pc PacketConn) error {
	return serve(ctx, pc, defaultServeConfig)
}

// ServeWithObserver behaves like Serve, invoking onPacket (when non-nil) for
// each received UDP datagram with one of "ok", "rate_limited", "ignored", or
// "write_error".
func ServeWithObserver(ctx context.Context, pc PacketConn, onPacket func(result string)) error {
	cfg := defaultServeConfig
	cfg.onPacket = onPacket
	return serve(ctx, pc, cfg)
}

func serve(ctx context.Context, pc PacketConn, cfg serveConfig) error {
	nowFn := cfg.now
	if nowFn == nil {
		nowFn = time.Now
	}
	observe := func(result string) {
		if cfg.onPacket != nil {
			cfg.onPacket(result)
		}
	}

	// A blocking ReadFrom does not observe ctx, so a watcher nudges the
	// deadline to unblock it on cancellation. stop ends the watcher when Serve
	// returns for another reason (a socket error) so it does not linger.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			_ = pc.SetReadDeadline(time.Now())
		case <-stop:
		}
	}()

	limiter := newTokenBucket(cfg.rate, cfg.burst, nowFn())
	buf := make([]byte, maxDatagram)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue // a stray deadline we did not set; keep serving
			}
			if errors.Is(err, net.ErrClosed) {
				return nil // the caller closed the socket: shutdown
			}
			return err
		}
		if !limiter.allow(nowFn()) {
			observe("rate_limited")
			continue
		}
		resp := answer(buf[:n], from)
		if resp == nil {
			observe("ignored")
			continue
		}
		if _, err := pc.WriteTo(resp, from); err != nil {
			observe("write_error")
			if ctx.Err() != nil {
				return nil
			}
			continue
		}
		observe("ok")
	}
}

// answer returns the reply for one datagram, or nil to ignore it.
func answer(b []byte, from net.Addr) []byte {
	if !IsPacket(b) {
		return nil
	}
	msg, err := Decode(b)
	if err != nil {
		return nil
	}
	if msg.Type != BindingRequest {
		return nil
	}
	ap, ok := addrPort(from)
	if !ok {
		return nil
	}
	return EncodeBindingResponse(msg.TransactionID, ap)
}

// addrPort converts a net.Addr to a netip.AddrPort, preferring the concrete
// *net.UDPAddr (which carries the address and port without re-parsing).
func addrPort(a net.Addr) (netip.AddrPort, bool) {
	if ua, ok := a.(*net.UDPAddr); ok && ua.IP != nil {
		ip, ok := netip.AddrFromSlice(ua.IP)
		if !ok {
			return netip.AddrPort{}, false
		}
		return netip.AddrPortFrom(ip.Unmap(), uint16(ua.Port)), true
	}
	ap, err := netip.ParseAddrPort(a.String())
	if err != nil {
		return netip.AddrPort{}, false
	}
	return ap, true
}

// Sentinel errors a Binding exchange returns, so a classifier can tell a
// blocked UDP path from a merely silent one (DetectNAT):
//
//   - ErrNoResponse: the request was sent but no reply arrived within the
//     timeout/retry budget — a silent server or a NAT/firewall dropping the
//     reply; indistinguishable from a blocked path on the client alone.
//   - ErrWrite: the request could not even be sent (no route, a socket error)
//     — the signature of UDP being blocked outright, before any reply.
//   - ErrResolve: the configured server address could not be resolved to an
//     IPv4 UDP address.
var (
	ErrNoResponse = errors.New("stun: no response")
	ErrWrite      = errors.New("stun: write")
	ErrResolve    = errors.New("stun: resolve")
)

// client is the timeout/retry policy for outbound Binding exchanges.
type client struct {
	timeout        time.Duration
	retries        int
	consensusGrace time.Duration // 0 uses defaultConsensusGrace
	res            resolver      // zero value uses defaultResolver
}

func (c client) grace() time.Duration {
	if c.consensusGrace > 0 {
		return c.consensusGrace
	}
	return defaultConsensusGrace
}

// Bind learns the server-reflexive address of pc as seen by server: it sends a
// Binding Request and returns the address server reports. It retries on timeout
// up to the default count. The read deadline is left cleared on return, so the
// caller (rung 2 hands the socket to QUIC) sees a socket with no pending
// deadline.
func Bind(ctx context.Context, pc PacketConn, server *net.UDPAddr) (netip.AddrPort, error) {
	return defaultClient.bind(ctx, pc, server)
}

func (c client) bind(ctx context.Context, pc PacketConn, server *net.UDPAddr) (netip.AddrPort, error) {
	mapped, _, err := c.bindRTT(ctx, pc, server)
	return mapped, err
}

// bindRTT is bind plus the round-trip time to the first accepted Binding
// Success Response, so a gather can report the STUN latency alongside the
// mapping (Bind keeps the narrower signature).
func (c client) bindRTT(ctx context.Context, pc PacketConn, server *net.UDPAddr) (netip.AddrPort, time.Duration, error) {
	if needsNAT64Synthesis(server) {
		if nat64, ok := netiface.NAT64(ctx); ok {
			server = synthesizeUDPAddrForNAT64(server, nat64)
		}
	}
	// Clear whatever deadline we set on the way out, so a later read on this
	// socket (a second Bind, or QUIC after the punch) is not cut short.
	// Registered before the context.AfterFunc defer so LIFO waits for any
	// in-flight cancel nudge to finish before clearing the deadline.
	defer func() { _ = pc.SetReadDeadline(time.Time{}) }()

	nudgeDone := make(chan struct{})
	stopNudge := context.AfterFunc(ctx, func() {
		defer close(nudgeDone)
		_ = pc.SetReadDeadline(time.Now())
	})
	defer func() {
		if !stopNudge() {
			<-nudgeDone
		}
	}()

	txID, err := NewTransactionID()
	if err != nil {
		return netip.AddrPort{}, 0, err
	}
	req := EncodeBindingRequest(txID)
	buf := make([]byte, maxDatagram)
	var lastErr error
	for attempt := 0; attempt < c.retries; attempt++ {
		if err := ctx.Err(); err != nil {
			return netip.AddrPort{}, 0, err
		}
		sent := time.Now()
		if _, err := pc.WriteTo(req, server); err != nil {
			return netip.AddrPort{}, 0, fmt.Errorf("%w to %s: %v", ErrWrite, server, err)
		}
		deadline := time.Now().Add(c.timeout)
		if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
			deadline = dl
		}
		if err := pc.SetReadDeadline(deadline); err != nil {
			return netip.AddrPort{}, 0, err
		}
		for {
			n, _, err := pc.ReadFrom(buf)
			if err != nil {
				if ctx.Err() != nil {
					return netip.AddrPort{}, 0, ctx.Err()
				}
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() {
					lastErr = fmt.Errorf("%w from %s", ErrNoResponse, server)
					break // resend
				}
				return netip.AddrPort{}, 0, err
			}
			msg, err := Decode(buf[:n])
			if err != nil {
				continue // malformed or not STUN; keep reading until the deadline
			}
			if msg.TransactionID != txID {
				continue // a stale or spoofed reply to another exchange
			}
			switch {
			case msg.Type != BindingSuccess:
				lastErr = fmt.Errorf("stun: %s answered with type 0x%04x", server, msg.Type)
			case !msg.HasMapped:
				lastErr = fmt.Errorf("stun: %s returned no mapped address", server)
			default:
				rtt := time.Since(sent)
				if rtt <= 0 {
					// Windows monotonic clock ticks can be coarser than a loopback round-trip.
					rtt = time.Nanosecond
				}
				return msg.Mapped, rtt, nil
			}
			break // a matching but unusable reply: retry
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("%w from %s", ErrNoResponse, server)
	}
	return netip.AddrPort{}, 0, lastErr
}

// bindOutcome is one Binding exchange's result: the address the server reported
// as this socket's mapping (invalid when it did not answer), the round trip to
// the first accepted response, and the failure when there was none.
type bindOutcome struct {
	mapped netip.AddrPort
	rtt    time.Duration
	err    error
}

// stunReader is the single reader over pc while one or more Binding exchanges
// are in flight. Two concurrent ReadFrom callers would steal each other's
// datagrams, so every response — for either server — is read here once and
// routed to the exchange whose transaction ID it carries. routes is fixed
// before run starts and never mutated, so no lock is needed.
type stunReader struct {
	pc     PacketConn
	routes map[[12]byte]chan []byte
	dlMu   sync.Mutex
	stop   atomic.Bool
	done   chan struct{}
}

// shutdown stops the reader promptly, waking any deadline-aware PacketConn
// (including ChanConn and *net.UDPConn) immediately and clearing the deadline
// before returning so a reused socket is never cut short.
func (r *stunReader) shutdown() {
	r.dlMu.Lock()
	r.stop.Store(true)
	_ = r.pc.SetReadDeadline(time.Now())
	r.dlMu.Unlock()
	<-r.done
	_ = r.pc.SetReadDeadline(time.Time{})
}

func (r *stunReader) run() {
	defer close(r.done)
	buf := make([]byte, maxDatagram)
	for {
		r.dlMu.Lock()
		if r.stop.Load() {
			r.dlMu.Unlock()
			return
		}
		// Keep a bounded poll deadline as a fallback for custom PacketConns
		// that ignore a past SetReadDeadline; deadline-aware conns (ChanConn,
		// *net.UDPConn) wake immediately on shutdown().
		err := r.pc.SetReadDeadline(time.Now().Add(readPollInterval))
		r.dlMu.Unlock()
		if err != nil {
			return
		}
		n, _, err := r.pc.ReadFrom(buf)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue // the poll deadline; re-check stop and keep reading
			}
			return // the socket closed or failed
		}
		msg, err := Decode(buf[:n])
		if err != nil {
			continue // malformed or not STUN
		}
		ch, ok := r.routes[msg.TransactionID]
		if !ok {
			continue // a stale or spoofed reply to another exchange
		}
		b := make([]byte, n)
		copy(b, buf[:n])
		select {
		case ch <- b:
		default: // an exchange that already has its reply: drop the extra
		}
	}
}

// bindOne runs one Binding exchange over the shared socket: it sends the
// request, waits for the reader to deliver a matching response, and retries on
// timeout up to the client's retry budget — the same per-attempt timing bindRTT
// uses, so a single dropped datagram still does not fail the gather.
func (c client) bindOne(ctx context.Context, pc PacketConn, server *net.UDPAddr, txID [12]byte, replies <-chan []byte) bindOutcome {
	if needsNAT64Synthesis(server) {
		if nat64, ok := netiface.NAT64(ctx); ok {
			server = synthesizeUDPAddrForNAT64(server, nat64)
		}
	}
	req := EncodeBindingRequest(txID)
	var lastErr error
	for attempt := 0; attempt < c.retries; attempt++ {
		if err := ctx.Err(); err != nil {
			return bindOutcome{err: err}
		}
		sent := time.Now()
		if _, err := pc.WriteTo(req, server); err != nil {
			return bindOutcome{err: fmt.Errorf("%w to %s: %v", ErrWrite, server, err)}
		}
		timer := time.NewTimer(c.timeout)
		select {
		case <-ctx.Done():
			timer.Stop()
			return bindOutcome{err: ctx.Err()}
		case <-timer.C:
			lastErr = fmt.Errorf("%w from %s", ErrNoResponse, server)
		case b := <-replies:
			timer.Stop()
			msg, err := Decode(b)
			if err != nil {
				lastErr = fmt.Errorf("%w from %s", ErrNoResponse, server)
				continue
			}
			if msg.Type != BindingSuccess {
				lastErr = fmt.Errorf("stun: %s answered with type 0x%04x", server, msg.Type)
				continue // a matching but unusable reply: retry
			}
			if !msg.HasMapped {
				lastErr = fmt.Errorf("stun: %s returned no mapped address", server)
				continue
			}
			rtt := time.Since(sent)
			if rtt <= 0 {
				rtt = time.Nanosecond
			}
			return bindOutcome{mapped: msg.Mapped, rtt: rtt}
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("%w from %s", ErrNoResponse, server)
	}
	return bindOutcome{err: lastErr}
}

// Leg is one STUN vantage: the configured server address and its resolved UDP
// address (nil when it did not resolve, with ResolveErr recording the failure).
type Leg struct {
	Server     string       // configured, e.g. "stun.cloudflare.com:3478"
	Addr       *net.UDPAddr // resolved udp4/udp6 address; nil when unresolvable
	ResolveErr error        // non-nil when Server failed to resolve (wraps ErrResolve)
}

// LegOutcome is one leg's result. Server is the configured address so a
// consumer (netcheck notes) needs no index zip. Addr is the resolved UDP
// address (nil when unresolvable). Err is nil when the leg answered.
type LegOutcome struct {
	Server string
	Addr   *net.UDPAddr
	Mapped netip.AddrPort // invalid when the leg did not answer
	RTT    time.Duration
	Err    error
}

type v6BindResult struct {
	outcome bindOutcome
	server  *net.UDPAddr
}

type consensusDecision int

const (
	consensusWait consensusDecision = iota
	consensusGrace
	consensusImmediate
)

func wrapResolveErr(server string, err error) error {
	if err != nil {
		return fmt.Errorf("%w %s: %w", ErrResolve, server, err)
	}
	return fmt.Errorf("%w %s", ErrResolve, server)
}

// evaluateConsensus decides whether the already-collected IPv4 leg outcomes are
// sufficient to stop waiting on remaining in-flight legs.
//   - >=2 legs agree on the same unmapped (ip, port) -> NATCone is final; exit
//     immediately when leg 0 is already done (answered or failed), or arm a
//     brief grace window when leg 0 is still pending so a healthy primary can
//     populate Mapped.
//   - >=2 legs share the same unmapped IP with different ports -> NATSymmetric;
//     exit immediately when leg 0 already has a same-IP different-port partner
//     or has already failed, otherwise arm the grace window for pending leg 0.
//   - >=2 legs answered with distinct IPs (provisional split-exit) -> arm the
//     brief grace window so a fast 3rd leg can still resolve cone/symmetric vs
//     split-exit without blocking on a dead 3rd leg.
func evaluateConsensus(outcomes []LegOutcome, finished, isDup []bool, dedupeByAddr bool) consensusDecision {
	type ans struct {
		idx int
		ap  netip.AddrPort
	}
	var answered []ans
	var seenAddr map[string]struct{}
	for i, o := range outcomes {
		if isDup[i] || o.Err != nil || !o.Mapped.IsValid() {
			continue
		}
		if dedupeByAddr && o.Addr != nil {
			if seenAddr == nil {
				seenAddr = make(map[string]struct{}, len(outcomes))
			}
			k := o.Addr.String()
			if _, dup := seenAddr[k]; dup {
				continue
			}
			seenAddr[k] = struct{}{}
		}
		answered = append(answered, ans{idx: i, ap: unmapAP(o.Mapped)})
	}
	if len(answered) < 2 {
		return consensusWait
	}

	leg0Pending := len(outcomes) > 0 && !finished[0]

	// Check NATCone: >=2 identical (ip, port).
	apCounts := make(map[netip.AddrPort]int, len(answered))
	for _, a := range answered {
		apCounts[a.ap]++
		if apCounts[a.ap] >= 2 {
			if leg0Pending {
				return consensusGrace
			}
			return consensusImmediate
		}
	}

	// Check NATSymmetric: >=2 on same IP with different ports.
	ipCounts := make(map[netip.Addr]int, len(answered))
	var leg0IP netip.Addr
	leg0Answered := false
	for _, a := range answered {
		ipCounts[a.ap.Addr()]++
		if a.idx == 0 {
			leg0IP = a.ap.Addr()
			leg0Answered = true
		}
	}
	for ip, cnt := range ipCounts {
		if cnt >= 2 {
			if leg0Pending {
				return consensusGrace
			}
			if !leg0Answered || ip == leg0IP {
				return consensusImmediate
			}
			return consensusGrace
		}
	}

	// >=2 distinct IPs (provisional split-exit): brief grace lets a fast 3rd
	// leg break the tie without stalling on a dead/hung leg.
	return consensusGrace
}

// bindLegs runs per-leg streaming Resolve + Binding exchanges concurrently over
// pc for all IPv4 legs (leg 0 first) plus an optional IPv6 server (pre-resolved
// via v6Server, or resolved concurrently from v6Hosts when v6Server is nil).
//
// Any IPv4 leg with Addr == nil && ResolveErr == nil && Server != "" resolves
// its own UDP address inside its goroutine and immediately proceeds to bind
// without waiting on other legs' DNS lookups. Once NAT classification consensus
// is reached (evaluateConsensus), remaining slow/hung legs are canceled via a
// child context without blocking on any hung DNS lookup. When v6Grace > 0 and
// both IPv4 and IPv6 are probed, any still-pending IPv6 query is bounded to at
// most v6Grace after IPv4 settles.
func (c client) bindLegs(ctx context.Context, pc PacketConn, legs []Leg, v6Server *net.UDPAddr, v6Hosts []string, v6Grace time.Duration, dedupeByAddr bool) ([]LegOutcome, v6BindResult, error) {
	wantV6 := v6Server != nil || len(v6Hosts) > 0
	if len(legs) == 0 && !wantV6 {
		return nil, v6BindResult{}, nil
	}

	needsV4Resolve := false
	for _, leg := range legs {
		if leg.Addr == nil && leg.ResolveErr == nil && leg.Server != "" {
			needsV4Resolve = true
			break
		}
	}
	if len(legs) == 1 && !wantV6 {
		leg := legs[0]
		if leg.ResolveErr != nil {
			return []LegOutcome{{Server: leg.Server, Err: leg.ResolveErr}}, v6BindResult{}, nil
		}
		addr := leg.Addr
		if addr == nil {
			if leg.Server == "" {
				return []LegOutcome{{Server: leg.Server, Err: ErrNoResponse}}, v6BindResult{}, nil
			}
			nat64, _ := netiface.NAT64(ctx)
			if err := ctx.Err(); err != nil {
				return nil, v6BindResult{}, err
			}
			type resolveRes struct {
				addr *net.UDPAddr
				err  error
			}
			rch := make(chan resolveRes, 1)
			go func() {
				a, e := c.res.resolveV4Leg(ctx, leg.Server, nat64)
				rch <- resolveRes{addr: a, err: e}
			}()
			var err error
			select {
			case rr := <-rch:
				addr, err = rr.addr, rr.err
			case <-ctx.Done():
				return []LegOutcome{{Server: leg.Server, Err: ctx.Err()}}, v6BindResult{}, nil
			}
			if err != nil {
				if ctx.Err() != nil {
					return []LegOutcome{{Server: leg.Server, Err: ctx.Err()}}, v6BindResult{}, nil
				}
				return []LegOutcome{{Server: leg.Server, Err: wrapResolveErr(leg.Server, err)}}, v6BindResult{}, nil
			}
		}
		mapped, rtt, err := c.bindRTT(ctx, pc, addr)
		return []LegOutcome{{Server: leg.Server, Addr: addr, Mapped: mapped, RTT: rtt, Err: err}}, v6BindResult{}, nil
	}
	if len(legs) == 0 && v6Server != nil {
		mapped, rtt, err := c.bindRTT(ctx, pc, v6Server)
		return nil, v6BindResult{outcome: bindOutcome{mapped: mapped, rtt: rtt, err: err}, server: v6Server}, nil
	}

	type legRoute struct {
		txID    [12]byte
		replies chan []byte
		active  bool
	}
	outcomes := make([]LegOutcome, len(legs))
	finished := make([]bool, len(legs))
	resolved := make([]bool, len(legs))
	isDup := make([]bool, len(legs))
	legRoutes := make([]legRoute, len(legs))
	routes := make(map[[12]byte]chan []byte, len(legs)+1)

	var (
		seenMu    sync.Mutex
		seenAddrs = make(map[string]int, len(legs))
	)
	useDedup := dedupeByAddr || needsV4Resolve

	pending := 0
	for i, leg := range legs {
		outcomes[i].Server = leg.Server
		outcomes[i].Addr = leg.Addr
		if leg.ResolveErr != nil {
			outcomes[i].Err = leg.ResolveErr
			finished[i] = true
			continue
		}
		if leg.Addr == nil && leg.Server == "" {
			outcomes[i].Err = ErrNoResponse
			finished[i] = true
			continue
		}
		if leg.Addr != nil {
			resolved[i] = true
			if useDedup {
				k := leg.Addr.String()
				if _, dup := seenAddrs[k]; dup {
					isDup[i] = true
					finished[i] = true
					continue
				}
				seenAddrs[k] = i
			}
		}
		tx, err := NewTransactionID()
		if err != nil {
			return nil, v6BindResult{}, err
		}
		ch := make(chan []byte, 1)
		routes[tx] = ch
		legRoutes[i] = legRoute{txID: tx, replies: ch, active: true}
		pending++
	}

	var (
		v6tx      [12]byte
		v6replies chan []byte
	)
	if wantV6 {
		var err error
		v6tx, err = NewTransactionID()
		if err != nil {
			return nil, v6BindResult{}, err
		}
		v6replies = make(chan []byte, 1)
		routes[v6tx] = v6replies
	}

	rd := &stunReader{
		pc:     pc,
		routes: routes,
		done:   make(chan struct{}),
	}
	go rd.run()

	type legEvent struct {
		idx      int
		addr     *net.UDPAddr
		resolved bool
		dup      bool
		mapped   netip.AddrPort
		rtt      time.Duration
		err      error
	}

	v4Ctx, v4Cancel := context.WithCancel(ctx)
	var (
		v4StopMu  sync.Mutex
		v4Stopped bool
		v4BindWG  sync.WaitGroup
	)
	stopV4 := func() {
		v4StopMu.Lock()
		if !v4Stopped {
			v4Stopped = true
			v4Cancel()
		}
		v4StopMu.Unlock()
		v4BindWG.Wait()
	}
	defer stopV4()

	// Run NAT64 discovery asynchronously only for unresolved IPv4 legs so native
	// IPv6 STUN probes and already-resolved IPv4 legs start immediately without
	// waiting up to 1.5s behind ipv4only.arpa.
	var (
		nat64Ready  chan struct{}
		nat64Result netiface.NAT64Prefix
	)
	if needsV4Resolve {
		nat64Ready = make(chan struct{})
		go func() {
			defer close(nat64Ready)
			nat64Result, _ = netiface.NAT64(v4Ctx)
		}()
	}

	legCh := make(chan legEvent, len(legs))
	for i, leg := range legs {
		if !legRoutes[i].active {
			continue
		}
		go func(idx int, lg Leg, lr legRoute) {
			addr := lg.Addr
			if addr == nil {
				var nat64 netiface.NAT64Prefix
				if nat64Ready != nil {
					select {
					case <-nat64Ready:
						nat64 = nat64Result
					case <-v4Ctx.Done():
						legCh <- legEvent{idx: idx, err: v4Ctx.Err()}
						return
					}
				}
				var rerr error
				addr, rerr = c.res.resolveV4Leg(v4Ctx, lg.Server, nat64)
				if rerr != nil {
					if ctx.Err() != nil {
						legCh <- legEvent{idx: idx, err: ctx.Err()}
						return
					}
					legCh <- legEvent{idx: idx, err: wrapResolveErr(lg.Server, rerr)}
					return
				}
				if useDedup {
					k := addr.String()
					seenMu.Lock()
					if prev, dup := seenAddrs[k]; dup && prev < idx {
						seenMu.Unlock()
						legCh <- legEvent{idx: idx, addr: addr, resolved: true, dup: true}
						return
					}
					seenAddrs[k] = idx
					seenMu.Unlock()
				}
			}
			v4StopMu.Lock()
			if v4Stopped || v4Ctx.Err() != nil {
				v4StopMu.Unlock()
				legCh <- legEvent{idx: idx, addr: addr, resolved: true, err: v4Ctx.Err()}
				return
			}
			v4BindWG.Add(1)
			v4StopMu.Unlock()

			res := c.bindOne(v4Ctx, pc, addr, lr.txID, lr.replies)
			v4BindWG.Done()
			legCh <- legEvent{
				idx:      idx,
				addr:     addr,
				resolved: true,
				mapped:   res.mapped,
				rtt:      res.rtt,
				err:      res.err,
			}
		}(i, leg, legRoutes[i])
	}

	var (
		v6Res     v6BindResult
		v6Ch      chan v6BindResult
		v6StopMu  sync.Mutex
		v6Stopped bool
		v6BindWG  sync.WaitGroup
		v6Cancel  context.CancelFunc
	)
	stopV6 := func() {
		v6StopMu.Lock()
		if !v6Stopped {
			v6Stopped = true
			if v6Cancel != nil {
				v6Cancel()
			}
		}
		v6StopMu.Unlock()
		v6BindWG.Wait()
	}
	defer stopV6()

	if wantV6 {
		var v6Ctx context.Context
		v6Ctx, v6Cancel = context.WithCancel(ctx)
		defer v6Cancel()
		v6Ch = make(chan v6BindResult, 1)
		go func() {
			addr := v6Server
			if addr == nil {
				var primary string
				var secs []string
				if len(v6Hosts) > 0 {
					primary = v6Hosts[0]
					secs = v6Hosts[1:]
				}
				addr = c.res.resolveV6(v6Ctx, primary, secs)
				if addr == nil {
					v6Ch <- v6BindResult{}
					return
				}
			}
			v6StopMu.Lock()
			if v6Stopped || v6Ctx.Err() != nil {
				v6StopMu.Unlock()
				v6Ch <- v6BindResult{outcome: bindOutcome{err: v6Ctx.Err()}, server: addr}
				return
			}
			v6BindWG.Add(1)
			v6StopMu.Unlock()

			res := c.bindOne(v6Ctx, pc, addr, v6tx, v6replies)
			v6BindWG.Done()
			v6Ch <- v6BindResult{outcome: res, server: addr}
		}()
	}

	applyEvent := func(ev legEvent) {
		if finished[ev.idx] {
			return
		}
		finished[ev.idx] = true
		if ev.resolved {
			resolved[ev.idx] = true
		}
		if ev.dup {
			isDup[ev.idx] = true
			return
		}
		if ev.addr != nil {
			outcomes[ev.idx].Addr = ev.addr
		}
		outcomes[ev.idx].Mapped = ev.mapped
		outcomes[ev.idx].RTT = ev.rtt
		outcomes[ev.idx].Err = ev.err
	}

	var graceTimer *time.Timer
	var graceC <-chan time.Time
	defer func() {
		if graceTimer != nil {
			graceTimer.Stop()
		}
	}()

	for pending > 0 {
		select {
		case ev := <-legCh:
			pending--
			applyEvent(ev)
			if pending == 0 {
				break
			}
			switch evaluateConsensus(outcomes, finished, isDup, useDedup) {
			case consensusImmediate:
				pending = 0
			case consensusGrace:
				if graceTimer == nil {
					graceTimer = time.NewTimer(c.grace())
					graceC = graceTimer.C
				}
			}
		case <-graceC:
			pending = 0
		case <-ctx.Done():
			pending = 0
		}
	}
	if graceTimer != nil {
		graceTimer.Stop()
	}

	// Cancel any remaining slow/hung IPv4 legs and wait for active bindOne calls
	// (which exit immediately on v4Cancel) without blocking on hung DNS lookups.
	stopV4()
	for {
		select {
		case ev := <-legCh:
			applyEvent(ev)
		default:
			goto drainedV4
		}
	}
drainedV4:
	for i := range outcomes {
		if isDup[i] {
			continue
		}
		if !finished[i] {
			if ctx.Err() != nil {
				outcomes[i].Err = ctx.Err()
			} else if resolved[i] {
				outcomes[i].Err = ErrNoResponse
			} else {
				outcomes[i].Err = wrapResolveErr(legs[i].Server, context.Canceled)
			}
		} else if ctx.Err() == nil && resolved[i] && errors.Is(outcomes[i].Err, context.Canceled) {
			// Canceled by consensus early exit, not parent cancellation.
			outcomes[i].Err = ErrNoResponse
		}
	}

	if wantV6 {
		select {
		case v6Res = <-v6Ch:
		default:
			if ctx.Err() != nil {
				stopV6()
				select {
				case v6Res = <-v6Ch:
				default:
				}
			} else if v6Grace > 0 && len(legs) > 0 {
				timer := time.NewTimer(v6Grace)
				select {
				case v6Res = <-v6Ch:
					timer.Stop()
				case <-timer.C:
					stopV6()
					select {
					case v6Res = <-v6Ch:
					default:
					}
				case <-ctx.Done():
					timer.Stop()
					stopV6()
					select {
					case v6Res = <-v6Ch:
					default:
					}
				}
			} else {
				select {
				case v6Res = <-v6Ch:
				case <-ctx.Done():
					stopV6()
					select {
					case v6Res = <-v6Ch:
					default:
					}
				}
			}
		}
		stopV6()
	}

	rd.shutdown()

	if useDedup {
		seenFinal := make(map[string]struct{}, len(outcomes))
		filtered := outcomes[:0]
		for i, o := range outcomes {
			if isDup[i] {
				continue
			}
			if o.Addr != nil {
				k := o.Addr.String()
				if _, dup := seenFinal[k]; dup {
					continue
				}
				seenFinal[k] = struct{}{}
			}
			filtered = append(filtered, o)
		}
		outcomes = filtered
	}

	return outcomes, v6Res, nil
}

// NAT classification values. They are the stable vocabulary the node publishes
// (proto.Msg.NAT over hello and candidates), the shared lease carries, and
// `ssh tunn.sh info --json` and `tunn netcheck` print. Every value says what
// the socket actually saw; none is inferred from a failure the client could not
// observe:
//
//   - NATCone: at least two answering legs reported the SAME (ip, port)
//     mapping — the NAT is endpoint-independent (a "cone"), so WAN punching can
//     work. This is the only positive, proven-cone result.
//   - NATSymmetric: no two legs agreed on (ip, port), and at least two reported
//     DIFFERENT ports on the SAME external IP — the NAT assigns a mapping per
//     destination, so WAN punching cannot work; the caller skips the punch
//     window and falls back to the relay.
//   - NATSplitExit: exactly two legs answered and reported DIFFERENT external
//     IPs (for example, a rule-based split-tunnel VPN routing one STUN server
//     direct and the other through a proxy). Not symmetric: the primary mapping
//     is retained and punching stays usable.
//   - NATUDPBlocked: the Binding Request could not even be sent (no route, a
//     socket error) — UDP egress is blocked outright.
//   - NATStunTimeout: the request was sent but no reply came within the timeout
//     and retries — a silent server, or a firewall dropping the replies.
//   - NATDisabled: STUN is turned off in configuration ("off"/empty primary);
//     no mapping was attempted.
//   - NATUnknown: fewer than two legs answered, or three or more legs answered
//     with no majority agreement.
const (
	NATCone        = "cone"
	NATSymmetric   = "symmetric"
	NATSplitExit   = "split-exit"
	NATUDPBlocked  = "udp-blocked"
	NATStunTimeout = "stun-timeout"
	NATDisabled    = "disabled"
	NATUnknown     = "unknown"
)

// ValidNAT reports whether s is one of the classification values, so a
// consumer of a value that arrived over the wire (proto.Msg.NAT) can reject a
// host-supplied string it does not recognize.
func ValidNAT(s string) bool {
	switch s {
	case NATCone, NATSymmetric, NATSplitExit, NATUDPBlocked, NATStunTimeout, NATDisabled, NATUnknown:
		return true
	}
	return false
}

// NATResult is the outcome of DetectNAT: the socket's NAT classification, leg
// 0's server-reflexive mapping (Mapped, invalid when leg 0 did not answer), a
// secondary non-leg-0 mapping (Mapped2, preferring a same-IP different-port
// sibling of leg 0 for symmetric stride prediction, falling back to the first
// answering non-leg-0 leg for split-exit external_alt), leg 0's round-trip
// (RTT), and the per-leg outcomes in leg order.
type NATResult struct {
	Class   string
	Mapped  netip.AddrPort
	Mapped2 netip.AddrPort
	RTT     time.Duration
	Legs    []LegOutcome // one per configured IPv4 leg, leg order; omitted from any JSON
}

// EffectiveLeg returns the index into r.Legs of the leg providing the usable
// IPv4 server-reflexive mapping for r, or -1 when there is none:
//   - 0 when leg 0 answered (r.Mapped is valid and r.Legs[0] answered);
//   - otherwise, when r.Class == NATCone, the index of the first answering leg
//     in r.Legs whose unmapped (ip, port) matches the consensus mapping agreed
//     on by at least two answering legs (using the same ordering as
//     classifyLegs);
//   - otherwise -1 (no substitution for NATUnknown, NATSplitExit, NATSymmetric,
//     or failure classes when leg 0 did not answer).
func (r NATResult) EffectiveLeg() int {
	if r.Mapped.IsValid() {
		if len(r.Legs) > 0 && r.Legs[0].Err == nil && r.Legs[0].Mapped.IsValid() {
			return 0
		}
		return -1
	}
	if r.Class != NATCone || len(r.Legs) < 2 {
		return -1
	}
	counts := make(map[netip.AddrPort]int, len(r.Legs))
	firstIdx := make(map[netip.AddrPort]int, len(r.Legs))
	for i, o := range r.Legs {
		if o.Err != nil || !o.Mapped.IsValid() {
			continue
		}
		u := unmapAP(o.Mapped)
		if counts[u] == 0 {
			firstIdx[u] = i
		}
		counts[u]++
		if counts[u] >= 2 {
			return firstIdx[u]
		}
	}
	return -1
}

// EffectiveMapped returns the usable IPv4 server-reflexive mapping for r:
//   - r.Mapped when leg 0 answered;
//   - otherwise, when r.Class == NATCone, the consensus (ip, port) mapping
//     agreed on by at least two answering legs in r.Legs (via EffectiveLeg);
//   - otherwise an invalid AddrPort (no substitution for NATUnknown,
//     NATSplitExit, NATSymmetric, or failure classes when leg 0 did not answer).
func (r NATResult) EffectiveMapped() netip.AddrPort {
	if r.Mapped.IsValid() {
		return r.Mapped
	}
	if idx := r.EffectiveLeg(); idx >= 0 && idx < len(r.Legs) {
		return r.Legs[idx].Mapped
	}
	return netip.AddrPort{}
}

func unmapAP(ap netip.AddrPort) netip.AddrPort {
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
}

// classifyLegs votes the NAT class over the answered leg mappings (in leg
// order). All mappings are unmapped before comparison so IPv4-in-IPv6 equals
// plain IPv4:
//   - >=2 legs with an identical (ip, port) -> NATCone
//   - else >=2 legs on the same ip with different ports -> NATSymmetric
//   - else exactly 2 answered legs (with different IPs) -> NATSplitExit
//   - otherwise -> NATUnknown
func classifyLegs(mapped []netip.AddrPort) string {
	if len(mapped) < 2 {
		return NATUnknown
	}
	aps := make([]netip.AddrPort, len(mapped))
	apCounts := make(map[netip.AddrPort]int, len(mapped))
	for i, m := range mapped {
		u := unmapAP(m)
		aps[i] = u
		apCounts[u]++
		if apCounts[u] >= 2 {
			return NATCone
		}
	}
	ipCounts := make(map[netip.Addr]int, len(aps))
	for _, u := range aps {
		ipCounts[u.Addr()]++
		if ipCounts[u.Addr()] >= 2 {
			return NATSymmetric
		}
	}
	if len(aps) == 2 {
		return NATSplitExit
	}
	return NATUnknown
}

// summarizeOutcomes folds per-leg outcomes into a NATResult. Mapped is always
// leg 0's mapping when leg 0 answered and invalid otherwise (no substitution).
// Mapped2 prefers the first answering non-leg-0 leg on leg 0's unmapped IP
// with a different port (preserving the symmetric stride pair when an earlier
// leg saw a different IP), falling back to the first answering non-leg-0 leg.
// When no leg answered, context cancellation returns an error; context
// deadline returns an error unless hasV6 is true (preserving a learned IPv6
// mapping).
func summarizeOutcomes(outcomes []LegOutcome, hasV6 bool) (NATResult, error) {
	if len(outcomes) == 0 {
		return NATResult{}, nil
	}
	var (
		answered        []netip.AddrPort
		mapped, mapped2 netip.AddrPort
		rtt             time.Duration
	)
	for i, o := range outcomes {
		if o.Err != nil || !o.Mapped.IsValid() {
			continue
		}
		answered = append(answered, o.Mapped)
		if i == 0 {
			mapped = o.Mapped
			rtt = o.RTT
		} else if !mapped2.IsValid() {
			mapped2 = o.Mapped
		}
	}
	if mapped.IsValid() {
		u0 := unmapAP(mapped)
		for i := 1; i < len(outcomes); i++ {
			o := outcomes[i]
			if o.Err != nil || !o.Mapped.IsValid() {
				continue
			}
			u := unmapAP(o.Mapped)
			if u.Addr() == u0.Addr() && u.Port() != u0.Port() {
				mapped2 = o.Mapped
				break
			}
		}
	}
	if len(answered) > 0 {
		return NATResult{
			Class:   classifyLegs(answered),
			Mapped:  mapped,
			Mapped2: mapped2,
			RTT:     rtt,
			Legs:    outcomes,
		}, nil
	}

	// No leg answered. A canceled context is not a NAT verdict the caller can
	// act on; a deadline is likewise an error unless IPv6 already succeeded.
	for _, o := range outcomes {
		if errors.Is(o.Err, context.Canceled) {
			return NATResult{}, o.Err
		}
	}
	if !hasV6 {
		for _, o := range outcomes {
			if errors.Is(o.Err, context.DeadlineExceeded) {
				return NATResult{}, o.Err
			}
		}
	}
	class := NATStunTimeout
	for _, o := range outcomes {
		if errors.Is(o.Err, ErrWrite) {
			class = NATUDPBlocked
			break
		}
	}
	return NATResult{Class: class, Legs: outcomes}, nil
}

// DetectNAT classifies the socket's NAT across the ordered IPv4 legs and
// reports leg 0's mapping and RTT, distinguishing failure modes explicitly. All
// legs are queried concurrently on
// pc, so the exchange costs one round trip rather than their sum. It returns an
// error only when it cannot classify at all — a canceled context; a blocked or
// silent server is itself a classification (NATUDPBlocked / NATStunTimeout) and
// comes back with a nil error so a caller (tunn netcheck, the node's hello) can
// report it.
func DetectNAT(ctx context.Context, pc PacketConn, legs []Leg) (NATResult, error) {
	return defaultClient.detectNAT(ctx, pc, legs)
}

func (c client) detectNAT(ctx context.Context, pc PacketConn, legs []Leg) (NATResult, error) {
	if len(legs) == 0 {
		return NATResult{}, nil
	}
	outcomes, _, err := c.bindLegs(ctx, pc, legs, nil, nil, 0, false)
	if err != nil {
		return NATResult{}, err
	}
	return summarizeOutcomes(outcomes, false)
}

// resolver encapsulates UDP address resolution; the unexported type lets unit
// tests inject a fake resolver without mutating a package-level variable.
type resolver struct {
	resolveUDPAddr func(ctx context.Context, network, addr string) (*net.UDPAddr, error)
}

var defaultResolver = resolver{resolveUDPAddr: resolveUDPAddrCtx}

func (r resolver) lookup(ctx context.Context, network, addr string) (*net.UDPAddr, error) {
	if r.resolveUDPAddr != nil {
		return r.resolveUDPAddr(ctx, network, addr)
	}
	return resolveUDPAddrCtx(ctx, network, addr)
}

// resolveUDPAddrCtx resolves addr for network ("udp", "udp4", or "udp6") using
// ctx-aware DNS and port lookups while preserving literal IPs (including IPv6
// %zone), service-name ports, and "udp4"/"udp6" family filtering.
func resolveUDPAddrCtx(ctx context.Context, network, addr string) (*net.UDPAddr, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	switch network {
	case "udp", "udp4", "udp6":
	default:
		return nil, net.UnknownNetworkError(network)
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	var port int
	if portStr != "" {
		if p, perr := strconv.Atoi(portStr); perr == nil {
			if p < 0 || p > 65535 {
				return nil, &net.AddrError{Err: "invalid port", Addr: portStr}
			}
			port = p
		} else {
			port, err = net.DefaultResolver.LookupPort(ctx, network, portStr)
			if err != nil {
				return nil, err
			}
		}
	}
	if host == "" {
		if network == "udp6" {
			return &net.UDPAddr{IP: net.IPv6unspecified, Port: port}, nil
		}
		return &net.UDPAddr{IP: net.IPv4zero, Port: port}, nil
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		zone := ip.Zone()
		ipNoZone := ip.WithZone("")
		switch network {
		case "udp4":
			if !ipNoZone.Is4() {
				return nil, &net.DNSError{Err: "no suitable address found", Name: host}
			}
			return &net.UDPAddr{IP: net.IP(ipNoZone.AsSlice()), Port: port}, nil
		case "udp6":
			if ipNoZone.Is4() {
				return nil, &net.DNSError{Err: "no suitable address found", Name: host}
			}
			return &net.UDPAddr{IP: net.IP(ipNoZone.AsSlice()), Port: port, Zone: zone}, nil
		default:
			return &net.UDPAddr{IP: net.IP(ipNoZone.AsSlice()), Port: port, Zone: zone}, nil
		}
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	for _, ipAddr := range ips {
		ip, ok := netip.AddrFromSlice(ipAddr.IP)
		if !ok {
			continue
		}
		ip = ip.Unmap()
		switch network {
		case "udp4":
			if !ip.Is4() {
				continue
			}
			return &net.UDPAddr{IP: net.IP(ip.AsSlice()), Port: port}, nil
		case "udp6":
			if ip.Is4() {
				continue
			}
			return &net.UDPAddr{IP: net.IP(ip.AsSlice()), Port: port, Zone: ipAddr.Zone}, nil
		default:
			return &net.UDPAddr{IP: net.IP(ip.AsSlice()), Port: port, Zone: ipAddr.Zone}, nil
		}
	}
	return nil, &net.DNSError{Err: "no suitable address found", Name: host}
}

// needsNAT64Synthesis reports whether addr is a globally routable public IPv4
// UDP address that could require RFC 6052 NAT64 synthesis on an IPv6-only host.
func needsNAT64Synthesis(addr *net.UDPAddr) bool {
	if addr == nil || addr.IP == nil {
		return false
	}
	ip, ok := netip.AddrFromSlice(addr.IP)
	if !ok {
		return false
	}
	ip = ip.Unmap()
	return ip.Is4() && netiface.IsPublic(ip)
}

// synthesizeUDPAddrForNAT64 converts a public IPv4 *net.UDPAddr into its
// RFC 6052 NAT64 IPv6 equivalent when nat64 is valid. Non-IPv4 and non-public
// addresses (e.g. loopback, RFC1918) are returned unchanged.
func synthesizeUDPAddrForNAT64(addr *net.UDPAddr, nat64 netiface.NAT64Prefix) *net.UDPAddr {
	if addr == nil || !nat64.IsValid() || addr.IP == nil {
		return addr
	}
	ip, ok := netip.AddrFromSlice(addr.IP)
	if !ok {
		return addr
	}
	ip = ip.Unmap()
	if !ip.Is4() || !netiface.IsPublic(ip) {
		return addr
	}
	v6, ok := nat64.Synthesize(ip)
	if !ok {
		return addr
	}
	return &net.UDPAddr{IP: net.IP(v6.AsSlice()), Port: addr.Port}
}

// resolveV4Leg resolves an IPv4 STUN server address. On an IPv6-only host with
// a discovered NAT64 prefix, literal public IPv4 addresses and resolved A
// records are synthesized into NAT64 IPv6 addresses, and hostnames that only
// resolve via DNS64 AAAA records are accepted as well.
func (r resolver) resolveV4Leg(ctx context.Context, server string, nat64 netiface.NAT64Prefix) (*net.UDPAddr, error) {
	if nat64.IsValid() {
		if host, portStr, err := net.SplitHostPort(server); err == nil {
			if ip, err := netip.ParseAddr(host); err == nil {
				ip = ip.Unmap()
				if ip.Is4() {
					port, perr := strconv.Atoi(portStr)
					if perr == nil && port >= 0 && port <= 65535 {
						raw := &net.UDPAddr{IP: net.IP(ip.AsSlice()), Port: port}
						return synthesizeUDPAddrForNAT64(raw, nat64), nil
					}
				}
			}
		}
		if a, err := r.lookup(ctx, "udp4", server); err == nil && a != nil {
			return synthesizeUDPAddrForNAT64(a, nat64), nil
		}
		if a6, err := r.lookup(ctx, "udp6", server); err == nil && a6 != nil && a6.IP != nil {
			if ip, ok := netip.AddrFromSlice(a6.IP); ok && nat64.Prefix().Contains(ip.Unmap()) {
				return a6, nil
			}
		}
	}
	return r.lookup(ctx, "udp4", server)
}

// ResolveV6 resolves an IPv6 ("udp6") STUN server address from primary and
// secondaries concurrently, returning the first valid IPv6 address.
// Returns nil when ctx is cancelled or none resolves to an IPv6 address.
func ResolveV6(ctx context.Context, primary string, secondaries []string) *net.UDPAddr {
	return defaultResolver.resolveV6(ctx, primary, secondaries)
}

func (r resolver) resolveV6(ctx context.Context, primary string, secondaries []string) *net.UDPAddr {
	if ctx.Err() != nil {
		return nil
	}
	cands := make([]string, 0, 1+len(secondaries))
	if primary != "" && primary != "off" {
		cands = append(cands, primary)
	}
	for _, s := range secondaries {
		if s == "" || s == "off" {
			continue
		}
		cands = append(cands, s)
	}
	if len(cands) == 0 {
		return nil
	}

	v6Ctx, v6Cancel := context.WithCancel(ctx)
	defer v6Cancel()

	resCh := make(chan *net.UDPAddr, len(cands))
	for _, host := range cands {
		go func(h string) {
			a, err := r.lookup(v6Ctx, "udp6", h)
			if err == nil && a != nil {
				resCh <- a
				return
			}
			resCh <- nil
		}(host)
	}

	for range len(cands) {
		select {
		case a := <-resCh:
			if a != nil {
				return a
			}
		case <-ctx.Done():
			return nil
		}
	}
	return nil
}

// ResolveDual resolves the ordered IPv4 legs (leg 0 = primary) and the optional
// IPv6 server concurrently. Secondaries that fail to resolve to IPv4 are
// retained in order with a nil Addr and ResolveErr wrapping ErrResolve so
// callers (e.g. netcheck) can report them; resolved secondaries are preserved
// even when leg 0 fails DNS so EffectiveMapped() secondary consensus can work;
// secondaries that duplicate an earlier resolved leg's address are dropped.
// Returns an error when ctx is cancelled or when no IPv4 leg and no IPv6 server
// resolves.
func ResolveDual(ctx context.Context, primary string, secondaries []string, wantV6 bool) ([]Leg, *net.UDPAddr, error) {
	return defaultResolver.resolveDual(ctx, primary, secondaries, wantV6)
}

func (r resolver) resolveDual(ctx context.Context, primary string, secondaries []string, wantV6 bool) ([]Leg, *net.UDPAddr, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var (
		wg        sync.WaitGroup
		v4Primary *net.UDPAddr
		err4      error
		v6Server  *net.UDPAddr
		secAddrs  = make([]*net.UDPAddr, len(secondaries))
		secErrs   = make([]error, len(secondaries))
	)
	// Start IPv6 STUN resolution immediately so it is never delayed behind an
	// uncached ipv4only.arpa NAT64 probe.
	if wantV6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v6Server = r.resolveV6(ctx, primary, secondaries)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		nat64, _ := netiface.NAT64(ctx)
		if ctx.Err() != nil {
			return
		}
		var v4WG sync.WaitGroup
		v4WG.Add(1)
		go func() {
			defer v4WG.Done()
			v4Primary, err4 = r.resolveV4Leg(ctx, primary, nat64)
		}()
		for i, s := range secondaries {
			if s == "" || s == "off" {
				continue
			}
			v4WG.Add(1)
			go func(idx int, server string) {
				defer v4WG.Done()
				secAddrs[idx], secErrs[idx] = r.resolveV4Leg(ctx, server, nat64)
			}(i, s)
		}
		v4WG.Wait()
	}()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}

	anyV4 := v4Primary != nil
	for _, a := range secAddrs {
		if a != nil {
			anyV4 = true
			break
		}
	}
	if !anyV4 && v6Server == nil {
		if err4 != nil {
			return nil, nil, err4
		}
		return nil, nil, fmt.Errorf("stun: failed to resolve %q", primary)
	}
	var v4 []Leg
	if anyV4 {
		seen := make(map[string]struct{}, 1+len(secondaries))
		v4 = make([]Leg, 0, 1+len(secondaries))
		if v4Primary != nil {
			seen[v4Primary.String()] = struct{}{}
			v4 = append(v4, Leg{Server: primary, Addr: v4Primary})
		} else {
			v4 = append(v4, Leg{Server: primary, ResolveErr: wrapResolveErr(primary, err4)})
		}
		for i, s := range secondaries {
			if s == "" || s == "off" {
				continue
			}
			addr := secAddrs[i]
			if addr == nil {
				v4 = append(v4, Leg{Server: s, ResolveErr: wrapResolveErr(s, secErrs[i])})
				continue
			}
			key := addr.String()
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			v4 = append(v4, Leg{Server: s, Addr: addr})
		}
	}
	return v4, v6Server, nil
}

// DualNATResult is the outcome of DetectNATDual / GatherDual: the IPv4 NAT
// classification and mapping (V4), plus the IPv6 server-reflexive mapping,
// RTT, and resolved server address (V6, V6RTT, V6Server) when an IPv6 STUN
// server was queried and answered.
type DualNATResult struct {
	V4       NATResult
	V6       netip.AddrPort
	V6RTT    time.Duration
	V6Server *net.UDPAddr
}

// DetectNATDual runs IPv4 multi-leg STUN (v4) and optional IPv6 STUN (v6Server)
// concurrently over the same dual-stack socket pc using a single
// TransactionID-demultiplexed stunReader. IPv6 is not a vote leg: it only fills
// V6/V6RTT. Any IPv4 leg with Addr == nil && ResolveErr == nil && Server != ""
// is resolved independently inside its leg goroutine so a slow/hung DNS lookup
// never blocks UDP probes on other legs. Once NAT classification consensus is
// reached, remaining slow legs are canceled promptly.
//
// When v6Server is nil, it behaves identically to DetectNAT for IPv4 only.
// When v4 is empty and v6Server is non-nil, it runs IPv6 STUN only.
// When v6Grace > 0 and both IPv4 and IPv6 are queried, once IPv4 settles, any
// still-pending IPv6 query is bounded to at most v6Grace more time so a
// blackholed IPv6 path never stalls IPv4 dials.
func DetectNATDual(ctx context.Context, pc PacketConn, v4 []Leg, v6Server *net.UDPAddr, v6Grace time.Duration) (DualNATResult, error) {
	return defaultClient.detectNATDual(ctx, pc, v4, v6Server, v6Grace)
}

func (c client) detectNATDual(ctx context.Context, pc PacketConn, v4 []Leg, v6Server *net.UDPAddr, v6Grace time.Duration) (DualNATResult, error) {
	if v6Server == nil {
		if len(v4) == 0 {
			return DualNATResult{}, nil
		}
		v4Res, err := c.detectNAT(ctx, pc, v4)
		return DualNATResult{V4: v4Res}, err
	}
	if len(v4) == 0 {
		mapped, rtt, err := c.bindRTT(ctx, pc, v6Server)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return DualNATResult{}, err
			}
			return DualNATResult{}, nil
		}
		return DualNATResult{V6: mapped, V6RTT: rtt, V6Server: v6Server}, nil
	}

	outcomes, v6Res, err := c.bindLegs(ctx, pc, v4, v6Server, nil, v6Grace, false)
	if err != nil {
		return DualNATResult{}, err
	}
	var out DualNATResult
	if v6Res.outcome.err == nil && v6Res.outcome.mapped.IsValid() {
		out.V6 = v6Res.outcome.mapped
		out.V6RTT = v6Res.outcome.rtt
		out.V6Server = v6Res.server
	}
	v4Res, err := summarizeOutcomes(outcomes, out.V6.IsValid())
	if err != nil {
		return DualNATResult{}, err
	}
	out.V4 = v4Res
	return out, nil
}

// GatherDual pipelines per-leg DNS resolution and STUN Binding exchanges for
// primary, secondaries, and optional IPv6 (wantV6) concurrently over pc,
// short-circuiting as soon as IPv4 NAT consensus is reached (with v6Grace
// bounding any remaining IPv6 wait). Unlike ResolveDual + DetectNATDual, a
// slow or hung DNS lookup on one leg never delays UDP probes on already-resolved
// legs, and resolved secondaries are preserved even if primary fails DNS so
// EffectiveMapped() secondary consensus works.
//
// Returns an error wrapping ErrResolve if no IPv4 leg resolves and no IPv6
// server resolves, or ctx.Err() if the context is canceled/expired with no
// answer.
func GatherDual(ctx context.Context, pc PacketConn, primary string, secondaries []string, wantV6 bool, v6Grace time.Duration) (DualNATResult, error) {
	return defaultClient.gatherDual(ctx, pc, primary, secondaries, wantV6, v6Grace)
}

func (c client) gatherDual(ctx context.Context, pc PacketConn, primary string, secondaries []string, wantV6 bool, v6Grace time.Duration) (DualNATResult, error) {
	if err := ctx.Err(); err != nil {
		return DualNATResult{}, err
	}
	if primary == "" || primary == "off" {
		return DualNATResult{}, wrapResolveErr(primary, nil)
	}

	legs := make([]Leg, 0, 1+len(secondaries))
	seenRaw := map[string]struct{}{primary: {}}
	legs = append(legs, Leg{Server: primary})
	for _, s := range secondaries {
		if s == "" || s == "off" {
			continue
		}
		if _, dup := seenRaw[s]; dup {
			continue
		}
		seenRaw[s] = struct{}{}
		legs = append(legs, Leg{Server: s})
	}

	var v6Hosts []string
	if wantV6 {
		v6Hosts = make([]string, 0, len(legs))
		for _, l := range legs {
			v6Hosts = append(v6Hosts, l.Server)
		}
	}

	outcomes, v6Res, err := c.bindLegs(ctx, pc, legs, nil, v6Hosts, v6Grace, true)
	if err != nil {
		return DualNATResult{}, err
	}

	var out DualNATResult
	if v6Res.outcome.err == nil && v6Res.outcome.mapped.IsValid() {
		out.V6 = v6Res.outcome.mapped
		out.V6RTT = v6Res.outcome.rtt
		out.V6Server = v6Res.server
	}

	anyV4Resolved := false
	var firstResolveErr error
	for _, o := range outcomes {
		if o.Addr != nil {
			anyV4Resolved = true
			break
		}
		if firstResolveErr == nil && errors.Is(o.Err, ErrResolve) {
			firstResolveErr = o.Err
		}
	}
	if !anyV4Resolved {
		if ctx.Err() != nil {
			if out.V6.IsValid() && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return out, nil
			}
			return DualNATResult{}, ctx.Err()
		}
		if v6Res.server != nil {
			return out, nil
		}
		if firstResolveErr != nil {
			return DualNATResult{}, firstResolveErr
		}
		return DualNATResult{}, wrapResolveErr(primary, nil)
	}

	v4Res, err := summarizeOutcomes(outcomes, out.V6.IsValid())
	if err != nil {
		return DualNATResult{}, err
	}
	out.V4 = v4Res
	return out, nil
}
