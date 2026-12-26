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
	timeout time.Duration
	retries int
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
	if nat64, ok := netiface.NAT64(ctx); ok {
		server = synthesizeUDPAddrForNAT64(server, nat64)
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
	stop   atomic.Bool
	done   chan struct{}
}

func (r *stunReader) run() {
	defer close(r.done)
	buf := make([]byte, maxDatagram)
	for {
		if r.stop.Load() {
			return
		}
		// A PacketConn whose ReadFrom is not deadline-driven (the rung-2
		// demultiplexed view) cannot be woken by a past deadline, so read with
		// a bounded deadline and re-check stop between polls. A datagram that
		// lands in the gap is buffered by the socket and read on the next poll,
		// so no reply is lost — only shutdown waits up to one interval.
		if err := r.pc.SetReadDeadline(time.Now().Add(readPollInterval)); err != nil {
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
	if nat64, ok := netiface.NAT64(ctx); ok {
		server = synthesizeUDPAddrForNAT64(server, nat64)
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
// consumer (netcheck notes) needs no index zip. Err is nil when the leg
// answered.
type LegOutcome struct {
	Server string
	Mapped netip.AddrPort // invalid when the leg did not answer
	RTT    time.Duration
	Err    error
}

// bindLegs runs Binding exchanges concurrently over pc for all IPv4 legs (leg 0
// first) plus an optional IPv6 server. A single reader (stunReader) demultiplexes
// replies by transaction ID, so all legs are in flight at once and the exchange
// costs one round trip rather than their sum. When v6Grace > 0 and both IPv4
// legs and v6Server are probed, any still-pending IPv6 query is bounded to at
// most v6Grace after all IPv4 legs finish.
func (c client) bindLegs(ctx context.Context, pc PacketConn, legs []Leg, v6Server *net.UDPAddr, v6Grace time.Duration) ([]LegOutcome, bindOutcome, error) {
	if len(legs) == 0 && v6Server == nil {
		return nil, bindOutcome{}, nil
	}
	if len(legs) == 1 && v6Server == nil {
		leg := legs[0]
		if leg.Addr == nil {
			err := leg.ResolveErr
			if err == nil {
				err = ErrNoResponse
			}
			return []LegOutcome{{Server: leg.Server, Err: err}}, bindOutcome{}, nil
		}
		mapped, rtt, err := c.bindRTT(ctx, pc, leg.Addr)
		return []LegOutcome{{Server: leg.Server, Mapped: mapped, RTT: rtt, Err: err}}, bindOutcome{}, nil
	}
	if len(legs) == 0 && v6Server != nil {
		mapped, rtt, err := c.bindRTT(ctx, pc, v6Server)
		return nil, bindOutcome{mapped: mapped, rtt: rtt, err: err}, nil
	}

	type legRoute struct {
		txID    [12]byte
		replies chan []byte
		active  bool
	}
	outcomes := make([]LegOutcome, len(legs))
	legRoutes := make([]legRoute, len(legs))
	routes := make(map[[12]byte]chan []byte, len(legs)+1)

	for i, leg := range legs {
		outcomes[i].Server = leg.Server
		if leg.Addr == nil {
			if leg.ResolveErr != nil {
				outcomes[i].Err = leg.ResolveErr
			} else {
				outcomes[i].Err = ErrNoResponse
			}
			continue
		}
		tx, err := NewTransactionID()
		if err != nil {
			return nil, bindOutcome{}, err
		}
		ch := make(chan []byte, 1)
		routes[tx] = ch
		legRoutes[i] = legRoute{txID: tx, replies: ch, active: true}
	}

	var (
		v6tx      [12]byte
		v6replies chan []byte
	)
	if v6Server != nil {
		var err error
		v6tx, err = NewTransactionID()
		if err != nil {
			return nil, bindOutcome{}, err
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

	var v4WG sync.WaitGroup
	for i, leg := range legs {
		if !legRoutes[i].active {
			continue
		}
		v4WG.Add(1)
		go func(idx int, addr *net.UDPAddr, lr legRoute) {
			defer v4WG.Done()
			res := c.bindOne(ctx, pc, addr, lr.txID, lr.replies)
			outcomes[idx].Mapped = res.mapped
			outcomes[idx].RTT = res.rtt
			outcomes[idx].Err = res.err
		}(i, leg.Addr, legRoutes[i])
	}

	var (
		v6Res    bindOutcome
		v6Ch     chan bindOutcome
		v6Cancel context.CancelFunc
	)
	if v6Server != nil {
		var v6Ctx context.Context
		v6Ctx, v6Cancel = context.WithCancel(ctx)
		defer v6Cancel()
		v6Ch = make(chan bindOutcome, 1)
		go func() {
			v6Ch <- c.bindOne(v6Ctx, pc, v6Server, v6tx, v6replies)
		}()
	}

	v4WG.Wait()

	if v6Server != nil {
		if v6Grace > 0 {
			timer := time.NewTimer(v6Grace)
			select {
			case v6Res = <-v6Ch:
				timer.Stop()
			case <-timer.C:
				v6Cancel()
				v6Res = <-v6Ch
			case <-ctx.Done():
				timer.Stop()
				v6Cancel()
				v6Res = <-v6Ch
			}
		} else {
			v6Res = <-v6Ch
		}
	}

	// Stop the reader: it observes stop between its bounded read-deadline polls,
	// then the deadline is cleared so a later read (QUIC after the punch) is not
	// cut short.
	rd.stop.Store(true)
	<-rd.done
	_ = pc.SetReadDeadline(time.Time{})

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
	outcomes, _, err := c.bindLegs(ctx, pc, legs, nil, 0)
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

// ResolveV6 resolves an IPv6 ("udp6") STUN server address from primary,
// falling back to secondaries in order when primary has no AAAA record.
// Returns nil when ctx is cancelled or none resolves to an IPv6 address.
func ResolveV6(ctx context.Context, primary string, secondaries []string) *net.UDPAddr {
	return defaultResolver.resolveV6(ctx, primary, secondaries)
}

func (r resolver) resolveV6(ctx context.Context, primary string, secondaries []string) *net.UDPAddr {
	if ctx.Err() != nil {
		return nil
	}
	resCh := make(chan *net.UDPAddr, 1)
	go func() {
		if a, err := r.lookup(ctx, "udp6", primary); err == nil && a != nil {
			resCh <- a
			return
		}
		for _, s := range secondaries {
			if ctx.Err() != nil {
				resCh <- nil
				return
			}
			if s == "" || s == "off" {
				continue
			}
			if a, err := r.lookup(ctx, "udp6", s); err == nil && a != nil {
				resCh <- a
				return
			}
		}
		resCh <- nil
	}()
	select {
	case a := <-resCh:
		return a
	case <-ctx.Done():
		return nil
	}
}

// ResolveDual resolves the ordered IPv4 legs (leg 0 = primary) and the optional
// IPv6 server concurrently. Secondaries that fail to resolve to IPv4 are
// retained in order with a nil Addr and ResolveErr wrapping ErrResolve so
// callers (e.g. netcheck) can report them; secondaries that duplicate an
// earlier resolved leg's address are dropped. Returns an error when ctx is
// cancelled or when neither the primary nor the v6 server resolves.
func ResolveDual(ctx context.Context, primary string, secondaries []string, wantV6 bool) ([]Leg, *net.UDPAddr, error) {
	return defaultResolver.resolveDual(ctx, primary, secondaries, wantV6)
}

func (r resolver) resolveDual(ctx context.Context, primary string, secondaries []string, wantV6 bool) ([]Leg, *net.UDPAddr, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	nat64, _ := netiface.NAT64(ctx)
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
	wg.Add(1)
	go func() {
		defer wg.Done()
		v4Primary, err4 = r.resolveV4Leg(ctx, primary, nat64)
	}()
	for i, s := range secondaries {
		if s == "" || s == "off" {
			continue
		}
		wg.Add(1)
		go func(idx int, server string) {
			defer wg.Done()
			secAddrs[idx], secErrs[idx] = r.resolveV4Leg(ctx, server, nat64)
		}(i, s)
	}
	if wantV6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v6Server = r.resolveV6(ctx, primary, secondaries)
		}()
	}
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
	if v4Primary == nil && v6Server == nil {
		if err4 != nil {
			return nil, nil, err4
		}
		return nil, nil, fmt.Errorf("stun: failed to resolve %q", primary)
	}
	var v4 []Leg
	if v4Primary != nil {
		seen := map[string]struct{}{v4Primary.String(): {}}
		v4 = make([]Leg, 0, 1+len(secondaries))
		v4 = append(v4, Leg{Server: primary, Addr: v4Primary})
		for i, s := range secondaries {
			if s == "" || s == "off" {
				continue
			}
			addr := secAddrs[i]
			if addr == nil {
				rerr := secErrs[i]
				if rerr != nil {
					rerr = fmt.Errorf("%w %s: %w", ErrResolve, s, rerr)
				} else {
					rerr = fmt.Errorf("%w %s", ErrResolve, s)
				}
				v4 = append(v4, Leg{Server: s, ResolveErr: rerr})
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

// DualNATResult is the outcome of DetectNATDual: the IPv4 NAT classification
// and mapping (V4), plus the IPv6 server-reflexive mapping and RTT (V6, V6RTT)
// when an IPv6 STUN server was queried and answered.
type DualNATResult struct {
	V4    NATResult
	V6    netip.AddrPort
	V6RTT time.Duration
}

// DetectNATDual runs IPv4 multi-leg STUN (v4) and optional IPv6 STUN (v6Server)
// concurrently over the same dual-stack socket pc using a single
// TransactionID-demultiplexed stunReader. IPv6 is not a vote leg: it only fills
// V6/V6RTT.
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
		return DualNATResult{V6: mapped, V6RTT: rtt}, nil
	}

	outcomes, v6Res, err := c.bindLegs(ctx, pc, v4, v6Server, v6Grace)
	if err != nil {
		return DualNATResult{}, err
	}
	var out DualNATResult
	if v6Res.err == nil && v6Res.mapped.IsValid() {
		out.V6 = v6Res.mapped
		out.V6RTT = v6Res.rtt
	}
	v4Res, err := summarizeOutcomes(outcomes, out.V6.IsValid())
	if err != nil {
		return DualNATResult{}, err
	}
	out.V4 = v4Res
	return out, nil
}
