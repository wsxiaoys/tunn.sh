package stun

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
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

// DetectSymmetric queries primary and secondary STUN servers over the same
// socket pc and reports the socket's server-reflexive mapping. symmetric is
// true when the two servers observe different mappings (a different IP or
// port), meaning the NAT assigns a mapping per destination — punching cannot
// work and the caller falls back to the relay (PRD §6e). If secondary does not
// answer, the check degrades to non-symmetric with primary's mapping rather
// than failing hard: a missing second server must not block the common case.
//
// A nil secondary (or one equal to primary) skips the comparison and reports
// non-symmetric. An error is returned only when primary — the mapping the
// caller needs regardless — cannot be learned.
func DetectSymmetric(ctx context.Context, pc PacketConn, primary, secondary *net.UDPAddr) (mapped netip.AddrPort, symmetric bool, err error) {
	return defaultClient.detectSymmetric(ctx, pc, primary, secondary)
}

func (c client) detectSymmetric(ctx context.Context, pc PacketConn, primary, secondary *net.UDPAddr) (netip.AddrPort, bool, error) {
	first, err := c.bind(ctx, pc, primary)
	if err != nil {
		return netip.AddrPort{}, false, err
	}
	if secondary == nil || secondary.String() == primary.String() {
		return first, false, nil
	}
	second, err := c.bind(ctx, pc, secondary)
	if err != nil {
		// One server is enough to report a mapping; only a second answer can
		// reveal per-destination mapping, so degrade instead of failing.
		return first, false, nil
	}
	return first, first != second, nil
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
//   - NATSymmetric: both answered with DIFFERENT mappings — the NAT assigns a
//     mapping per destination, so WAN punching cannot work; the caller skips
//     the punch window and falls back to the relay.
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
	case NATCone, NATSymmetric, NATUDPBlocked, NATStunTimeout, NATDisabled, NATUnknown:
		return true
	}
	return false
}

// NATResult is the outcome of DetectNAT: the socket's NAT classification, the
// server-reflexive mapping when one was learned, and the primary round-trip.
// Mapped is the zero AddrPort (invalid) when no mapping was learned.
type NATResult struct {
	Class  string
	Mapped netip.AddrPort
	RTT    time.Duration
}

// DetectNAT classifies the socket's NAT with the dual-STUN test and reports the
// primary RTT, distinguishing the failure modes DetectSymmetric folds into a
// bare error. It returns an error only when it cannot classify at all — a
// canceled context; a blocked or silent primary is itself a classification
// (NATUDPBlocked / NATStunTimeout) and comes back with a nil error so a caller
// (tunn netcheck, the node's hello) can report it.
//
// secondary may be nil (or equal to primary), in which case the cone/symmetric
// comparison is skipped and the class is NATUnknown when the primary answered.
func DetectNAT(ctx context.Context, pc PacketConn, primary, secondary *net.UDPAddr) (NATResult, error) {
	return defaultClient.detectNAT(ctx, pc, primary, secondary)
}

func (c client) detectNAT(ctx context.Context, pc PacketConn, primary, secondary *net.UDPAddr) (NATResult, error) {
	first, rtt, err := c.bindRTT(ctx, pc, primary)
	if err != nil {
		// A canceled context is the one failure that is not a NAT verdict the
		// caller can act on; every other error names a class.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return NATResult{}, err
		}
		class := NATStunTimeout
		if errors.Is(err, ErrWrite) {
			class = NATUDPBlocked
		}
		return NATResult{Class: class}, nil
	}
	if secondary == nil || secondary.String() == primary.String() {
		return NATResult{Class: NATUnknown, Mapped: first, RTT: rtt}, nil
	}
	second, _, err := c.bindRTT(ctx, pc, secondary)
	if err != nil {
		// The mapping is real, but without a second vantage the comparison is
		// inconclusive: report it honestly rather than claiming a cone.
		return NATResult{Class: NATUnknown, Mapped: first, RTT: rtt}, nil
	}
	if first == second {
		return NATResult{Class: NATCone, Mapped: first, RTT: rtt}, nil
	}
	return NATResult{Class: NATSymmetric, Mapped: first, RTT: rtt}, nil
}
