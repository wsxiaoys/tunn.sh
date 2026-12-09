package stun

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// PacketConn is the datagram socket a STUN exchange runs over: the subset of
// net.PacketConn that Serve, Bind and DetectSymmetric use. A real *net.UDPConn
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
)

// defaultClient is the timeout/retry policy Bind and DetectSymmetric use; the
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
// ctx is canceled (then it returns nil) or the socket fails. It never panics on
// hostile input: any datagram that is not a well-formed Binding Request —
// malformed, truncated, wrong cookie, another STUN type, or TURN data sharing
// the socket (see IsPacket) — is ignored, and a write failure on one datagram
// does not stop the server.
//
// Callers that want the socket closed on shutdown should cancel ctx and/or
// close pc; Serve returns nil once the read unblocks.
func Serve(ctx context.Context, pc PacketConn) error {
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
		resp := answer(buf[:n], from)
		if resp == nil {
			continue
		}
		if _, err := pc.WriteTo(resp, from); err != nil && ctx.Err() != nil {
			return nil
		}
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
var (
	ErrNoResponse = errors.New("stun: no response")
	ErrWrite      = errors.New("stun: write")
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
// mapping (Bind and DetectSymmetric keep the narrower signature).
func (c client) bindRTT(ctx context.Context, pc PacketConn, server *net.UDPAddr) (netip.AddrPort, time.Duration, error) {
	// Clear whatever deadline we set on the way out, so a later read on this
	// socket (a second Bind, or QUIC after the punch) is not cut short.
	defer func() { _ = pc.SetReadDeadline(time.Time{}) }()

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
				return msg.Mapped, time.Since(sent), nil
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
			return bindOutcome{mapped: msg.Mapped, rtt: time.Since(sent)}
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("%w from %s", ErrNoResponse, server)
	}
	return bindOutcome{err: lastErr}
}

// bindPair runs the primary and secondary Binding exchanges concurrently over
// pc. A single reader (stunReader) demultiplexes the two replies by transaction
// ID, so both requests are in flight at once and the exchange costs
// max(RTT_primary, RTT_secondary) instead of their sum. primary and secondary
// must be distinct; a nil or equal secondary is handled by bindRTT.
func (c client) bindPair(ctx context.Context, pc PacketConn, primary, secondary *net.UDPAddr) (bindOutcome, bindOutcome) {
	ptx, err := NewTransactionID()
	if err != nil {
		return bindOutcome{err: err}, bindOutcome{err: err}
	}
	stx, err := NewTransactionID()
	if err != nil {
		return bindOutcome{err: err}, bindOutcome{err: err}
	}
	preplies := make(chan []byte, 1)
	sreplies := make(chan []byte, 1)
	rd := &stunReader{
		pc:     pc,
		routes: map[[12]byte]chan []byte{ptx: preplies, stx: sreplies},
		done:   make(chan struct{}),
	}
	go rd.run()

	var wg sync.WaitGroup
	var first, second bindOutcome
	wg.Add(2)
	go func() { defer wg.Done(); first = c.bindOne(ctx, pc, primary, ptx, preplies) }()
	go func() { defer wg.Done(); second = c.bindOne(ctx, pc, secondary, stx, sreplies) }()
	wg.Wait()

	// Stop the reader: it observes stop between its bounded read-deadline polls,
	// then the deadline is cleared so a later read (QUIC after the punch) is not
	// cut short.
	rd.stop.Store(true)
	<-rd.done
	_ = pc.SetReadDeadline(time.Time{})
	return first, second
}

// DetectSymmetric queries primary and secondary STUN servers over the same
// socket pc and reports the socket's server-reflexive mapping. symmetric is
// true only when the two servers observe different ports on the same external
// IP (NATSymmetric), meaning the NAT assigns a mapping per destination —
// punching cannot work and the caller falls back to the relay (PRD §6e). Two
// different external IPs (NATSplitExit, e.g. a rule-based split-tunnel VPN)
// report symmetric == false so the primary mapping is retained. The two servers
// are queried concurrently (see DetectNAT). When only one server answers, the
// check degrades to non-symmetric with that server's mapping rather than
// failing hard: a missing second server must not block the common case.
//
// A nil secondary (or one equal to primary) skips the comparison and reports
// non-symmetric. An error is returned only when no server reports a mapping —
// the mapping the caller needs besides.
func DetectSymmetric(ctx context.Context, pc PacketConn, primary, secondary *net.UDPAddr) (mapped netip.AddrPort, symmetric bool, err error) {
	return defaultClient.detectSymmetric(ctx, pc, primary, secondary)
}

func (c client) detectSymmetric(ctx context.Context, pc PacketConn, primary, secondary *net.UDPAddr) (netip.AddrPort, bool, error) {
	res, err := c.detectNAT(ctx, pc, primary, secondary)
	if err != nil {
		return netip.AddrPort{}, false, err
	}
	if !res.Mapped.IsValid() {
		// Neither server reported a mapping; the caller needs one to proceed.
		if res.Class == NATUDPBlocked {
			return netip.AddrPort{}, false, fmt.Errorf("%w to %s", ErrWrite, primary)
		}
		return netip.AddrPort{}, false, fmt.Errorf("%w from %s", ErrNoResponse, primary)
	}
	return res.Mapped, res.Class == NATSymmetric, nil
}

// NAT classification values. They are the stable vocabulary the node publishes
// (proto.Msg.NAT over hello and candidates), the shared lease carries, and
// `ssh tunn.sh info --json` and `tunn netcheck` print. Every value says what
// the socket actually saw; none is inferred from a failure the client could not
// observe:
//
//   - NATCone: primary and a distinct secondary both answered with the SAME
//     mapping — the NAT is endpoint-independent (a "cone"), so WAN punching can
//     work. This is the only positive, proven-cone result.
//   - NATSymmetric: both answered with DIFFERENT ports on the SAME external IP
//     — the NAT assigns a mapping per destination, so WAN punching cannot work;
//     the caller skips the punch window and falls back to the relay.
//   - NATSplitExit: both answered with DIFFERENT external IPs (for example, a
//     rule-based split-tunnel VPN routing one STUN server direct and the other
//     through a proxy). Not symmetric: the primary mapping is retained and
//     punching stays usable.
//   - NATUDPBlocked: the Binding Request could not even be sent (no route, a
//     socket error) — UDP egress is blocked outright.
//   - NATStunTimeout: the request was sent but no reply came within the timeout
//     and retries — a silent server, or a firewall dropping the replies.
//   - NATDisabled: STUN is turned off in configuration ("off"/empty primary);
//     no mapping was attempted.
//   - NATUnknown: primary answered but the symmetric test was inconclusive —
//     the secondary is unconfigured, its address equals the primary, or it did
//     not answer. The mapping is real but cannot be called a cone.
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

// NATResult is the outcome of DetectNAT: the socket's NAT classification, the
// primary server-reflexive mapping (Mapped), the secondary server's mapping
// (Mapped2, populated whenever both primary and secondary answered — cone,
// symmetric, or split-exit), and the primary round-trip. Mapped is the zero
// AddrPort (invalid) when no mapping was learned.
type NATResult struct {
	Class   string
	Mapped  netip.AddrPort
	Mapped2 netip.AddrPort
	RTT     time.Duration
}

func unmapAP(ap netip.AddrPort) netip.AddrPort {
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
}

// classifyPair classifies a dual-STUN answer pair: identical mappings prove a
// cone; distinct external IPs indicate a split-tunnel exit (not symmetric);
// same IP with different ports is a true symmetric NAT. Both operands are
// unmapped before comparison so an IPv4-in-IPv6 mapping equals its plain IPv4
// counterpart.
func classifyPair(first, second netip.AddrPort) string {
	a, b := unmapAP(first), unmapAP(second)
	switch {
	case a == b:
		return NATCone
	case a.Addr() != b.Addr():
		return NATSplitExit
	default:
		return NATSymmetric
	}
}

// DetectNAT classifies the socket's NAT with the dual-STUN test and reports the
// primary RTT, distinguishing the failure modes DetectSymmetric folds into a
// bare error. The two servers are queried concurrently on pc, so the exchange
// costs one round trip rather than their sum. It returns an error only when it
// cannot classify at all — a canceled context; a blocked or silent server is
// itself a classification (NATUDPBlocked / NATStunTimeout) and comes back with
// a nil error so a caller (tunn netcheck, the node's hello) can report it.
//
// secondary may be nil (or equal to primary), in which case the cone/symmetric
// comparison is skipped and the class is NATUnknown when the primary answered.
// When only the secondary answers, its mapping is reported (NATUnknown) rather
// than dropped.
func DetectNAT(ctx context.Context, pc PacketConn, primary, secondary *net.UDPAddr) (NATResult, error) {
	return defaultClient.detectNAT(ctx, pc, primary, secondary)
}

func (c client) detectNAT(ctx context.Context, pc PacketConn, primary, secondary *net.UDPAddr) (NATResult, error) {
	if secondary == nil || secondary.String() == primary.String() {
		first, rtt, err := c.bindRTT(ctx, pc, primary)
		if err != nil {
			return classifySingleFailure(err)
		}
		return NATResult{Class: NATUnknown, Mapped: first, RTT: rtt}, nil
	}

	first, second := c.bindPair(ctx, pc, primary, secondary)
	switch {
	case first.err == nil && second.err == nil:
		class := classifyPair(first.mapped, second.mapped)
		return NATResult{Class: class, Mapped: first.mapped, Mapped2: second.mapped, RTT: first.rtt}, nil
	case first.err == nil:
		// The primary answered but the second vantage did not: the mapping is
		// real, but without a second answer the comparison is inconclusive.
		return NATResult{Class: NATUnknown, Mapped: first.mapped, RTT: first.rtt}, nil
	case second.err == nil:
		// The primary failed or timed out but the secondary answered: keep the
		// mapping and degrade to unknown rather than losing the srflx entirely.
		return NATResult{Class: NATUnknown, Mapped: second.mapped, RTT: second.rtt}, nil
	}
	// Neither server answered. A canceled context is the one failure that is
	// not a NAT verdict the caller can act on.
	if errors.Is(first.err, context.Canceled) || errors.Is(first.err, context.DeadlineExceeded) {
		return NATResult{}, first.err
	}
	if errors.Is(second.err, context.Canceled) || errors.Is(second.err, context.DeadlineExceeded) {
		return NATResult{}, second.err
	}
	class := NATStunTimeout
	if errors.Is(first.err, ErrWrite) || errors.Is(second.err, ErrWrite) {
		class = NATUDPBlocked
	}
	return NATResult{Class: class}, nil
}

// classifySingleFailure maps a single-server failure to a NAT verdict. A
// canceled context is the one failure that is not a verdict the caller can act
// on; every other error names a class.
func classifySingleFailure(err error) (NATResult, error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return NATResult{}, err
	}
	class := NATStunTimeout
	if errors.Is(err, ErrWrite) {
		class = NATUDPBlocked
	}
	return NATResult{Class: class}, nil
}

// ResolveV6 resolves an IPv6 ("udp6") STUN server address from primary,
// falling back to secondary when primary has no AAAA record. Returns nil when
// neither resolves to an IPv6 address.
func ResolveV6(primary, secondary string) *net.UDPAddr {
	if a, err := net.ResolveUDPAddr("udp6", primary); err == nil && a != nil {
		return a
	}
	if secondary != "" && secondary != "off" {
		if a, err := net.ResolveUDPAddr("udp6", secondary); err == nil && a != nil {
			return a
		}
	}
	return nil
}

// ResolveDual resolves STUN server addresses by address family concurrently:
// v4Primary and (when configured) v4Secondary over "udp4", and — only when
// wantV6 is true — v6Server over "udp6" (trying primary first and falling back
// to secondary when primary has no AAAA record). Returns an error only when
// neither v4Primary nor v6Server resolves.
func ResolveDual(primary, secondary string, wantV6 bool) (v4Primary, v4Secondary, v6Server *net.UDPAddr, err error) {
	hasSec := secondary != "" && secondary != "off"
	var (
		wg   sync.WaitGroup
		err4 error
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		v4Primary, err4 = net.ResolveUDPAddr("udp4", primary)
	}()
	if hasSec {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v4Secondary, _ = net.ResolveUDPAddr("udp4", secondary)
		}()
	}
	if wantV6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v6Server = ResolveV6(primary, secondary)
		}()
	}
	wg.Wait()
	if v4Primary == nil && v6Server == nil {
		if err4 != nil {
			return nil, nil, nil, err4
		}
		return nil, nil, nil, fmt.Errorf("stun: failed to resolve %q", primary)
	}
	return v4Primary, v4Secondary, v6Server, nil
}

// DualNATResult is the outcome of DetectNATDual: the IPv4 NAT classification
// and mapping (V4), plus the IPv6 server-reflexive mapping and RTT (V6, V6RTT)
// when an IPv6 STUN server was queried and answered.
type DualNATResult struct {
	V4    NATResult
	V6    netip.AddrPort
	V6RTT time.Duration
}

// DetectNATDual runs IPv4 dual-STUN (v4Primary + optional v4Secondary) and
// optional IPv6 STUN (v6Server) concurrently over the same dual-stack socket pc
// using a single TransactionID-demultiplexed stunReader.
//
// When v6Server is nil, it behaves identically to DetectNAT for IPv4 only.
// When v4Primary is nil and v6Server is non-nil, it runs IPv6 STUN only.
// When v6Grace > 0 and both IPv4 and IPv6 are queried, once IPv4 settles, any
// still-pending IPv6 query is bounded to at most v6Grace more time so a
// blackholed IPv6 path never stalls IPv4 dials.
func DetectNATDual(ctx context.Context, pc PacketConn, v4Primary, v4Secondary, v6Server *net.UDPAddr, v6Grace time.Duration) (DualNATResult, error) {
	return defaultClient.detectNATDual(ctx, pc, v4Primary, v4Secondary, v6Server, v6Grace)
}

func (c client) detectNATDual(ctx context.Context, pc PacketConn, v4Primary, v4Secondary, v6Server *net.UDPAddr, v6Grace time.Duration) (DualNATResult, error) {
	if v6Server == nil {
		if v4Primary == nil {
			return DualNATResult{}, nil
		}
		v4, err := c.detectNAT(ctx, pc, v4Primary, v4Secondary)
		return DualNATResult{V4: v4}, err
	}
	if v4Primary == nil {
		mapped, rtt, err := c.bindRTT(ctx, pc, v6Server)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return DualNATResult{}, err
			}
			return DualNATResult{}, nil
		}
		return DualNATResult{V6: mapped, V6RTT: rtt}, nil
	}

	hasSecondary := v4Secondary != nil && v4Secondary.String() != v4Primary.String()
	ptx, err := NewTransactionID()
	if err != nil {
		return DualNATResult{}, err
	}
	v6tx, err := NewTransactionID()
	if err != nil {
		return DualNATResult{}, err
	}
	preplies := make(chan []byte, 1)
	v6replies := make(chan []byte, 1)
	routes := map[[12]byte]chan []byte{
		ptx:  preplies,
		v6tx: v6replies,
	}
	var stx [12]byte
	var sreplies chan []byte
	if hasSecondary {
		stx, err = NewTransactionID()
		if err != nil {
			return DualNATResult{}, err
		}
		sreplies = make(chan []byte, 1)
		routes[stx] = sreplies
	}

	rd := &stunReader{
		pc:     pc,
		routes: routes,
		done:   make(chan struct{}),
	}
	go rd.run()

	var (
		v4WG   sync.WaitGroup
		first  bindOutcome
		second bindOutcome
	)
	v4WG.Add(1)
	go func() { defer v4WG.Done(); first = c.bindOne(ctx, pc, v4Primary, ptx, preplies) }()
	if hasSecondary {
		v4WG.Add(1)
		go func() { defer v4WG.Done(); second = c.bindOne(ctx, pc, v4Secondary, stx, sreplies) }()
	}

	v6Ctx, v6Cancel := context.WithCancel(ctx)
	defer v6Cancel()
	v6Ch := make(chan bindOutcome, 1)
	go func() {
		v6Ch <- c.bindOne(v6Ctx, pc, v6Server, v6tx, v6replies)
	}()

	v4WG.Wait()

	var v6Res bindOutcome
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

	rd.stop.Store(true)
	<-rd.done
	_ = pc.SetReadDeadline(time.Time{})

	var out DualNATResult
	if v6Res.err == nil && v6Res.mapped.IsValid() {
		out.V6 = v6Res.mapped
		out.V6RTT = v6Res.rtt
	}

	if !hasSecondary {
		if first.err != nil {
			if out.V6.IsValid() && errors.Is(first.err, context.DeadlineExceeded) {
				out.V4 = NATResult{Class: NATStunTimeout}
				return out, nil
			}
			v4, err := classifySingleFailure(first.err)
			if err != nil {
				return DualNATResult{}, err
			}
			out.V4 = v4
			return out, nil
		}
		out.V4 = NATResult{Class: NATUnknown, Mapped: first.mapped, RTT: first.rtt}
		return out, nil
	}

	switch {
	case first.err == nil && second.err == nil:
		class := classifyPair(first.mapped, second.mapped)
		out.V4 = NATResult{Class: class, Mapped: first.mapped, Mapped2: second.mapped, RTT: first.rtt}
	case first.err == nil:
		out.V4 = NATResult{Class: NATUnknown, Mapped: first.mapped, RTT: first.rtt}
	case second.err == nil:
		out.V4 = NATResult{Class: NATUnknown, Mapped: second.mapped, RTT: second.rtt}
	default:
		if errors.Is(first.err, context.Canceled) {
			return DualNATResult{}, first.err
		}
		if errors.Is(second.err, context.Canceled) {
			return DualNATResult{}, second.err
		}
		if !out.V6.IsValid() {
			if errors.Is(first.err, context.DeadlineExceeded) {
				return DualNATResult{}, first.err
			}
			if errors.Is(second.err, context.DeadlineExceeded) {
				return DualNATResult{}, second.err
			}
		}
		class := NATStunTimeout
		if errors.Is(first.err, ErrWrite) || errors.Is(second.err, ErrWrite) {
			class = NATUDPBlocked
		}
		out.V4 = NATResult{Class: class}
	}
	return out, nil
}
