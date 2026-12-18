package dial

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net"
	"strconv"
	"time"

	"tunn.sh/internal/x/link"
)

// errWarmNoResume is returned by warmTicketDial when the peer completed the
// TLS handshake without resuming a cached session (e.g. rotated ticket key).
var errWarmNoResume = errors.New("warm: session did not resume")

// warmTicketWin is the winning candidate returned by warmTicketRace.
type warmTicketWin struct {
	cand link.Candidate
	pipe *quicPipe
	rtt  time.Duration
}

// warmTicketDial opens one warm (ticket-only) direct QUIC link to c, resuming
// a cached TLS session in 0-RTT. It is the single shared implementation used
// by both `tunn dial` (ticketDirectRace) and `tunn ping` (Prober.Dial with
// TicketOnly).
//
// Unified warm-ticket contract:
//   - DialEarly with pinTLSTicketCached(hostPub, flags, cache); wait for
//     HandshakeComplete under timeout/ctx and close the QUIC connection on
//     timeout, cancellation, or handshake failure.
//   - TLS.DidResume == false (ticket key rotated / no resumption) → close and
//     return errWarmNoResume; never fall back to a non-resumed 1-RTT
//     connection inside the warm path.
//   - TLS.DidResume == true and opening the stream returns quic.Err0RTTRejected
//     → recover via openDirectRung3(..., early=false) (qconn.NextConnection
//     and open the stream on the resumed 1-RTT connection); this is a warm hit,
//     not a miss. Do not attach earlyLink (the completed handshake already
//     proves the path).
func warmTicketDial(ctx context.Context, udp *udpTransport, c link.Candidate, hostPub ed25519.PublicKey, flags byte, cache *ticketCache, allow0RTT bool, timeout time.Duration) (*quicPipe, error) {
	if udp == nil || udp.quicTransport() == nil {
		return nil, errors.New("no direct transport")
	}
	if len(hostPub) == 0 {
		return nil, errors.New("warm: missing host key")
	}
	addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
	if err != nil {
		return nil, err
	}
	dctx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		dctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	tlsx := pinTLSTicketCached(hostPub, flags, cache)
	qconn, err := udp.dialQUIC(dctx, addr, tlsx, quicConfig(), allow0RTT)
	if err != nil {
		return nil, err
	}
	select {
	case <-qconn.HandshakeComplete():
	case <-qconn.Context().Done():
		_ = qconn.CloseWithError(0, "")
		return nil, context.Cause(qconn.Context())
	case <-dctx.Done():
		_ = qconn.CloseWithError(0, "")
		return nil, dctx.Err()
	}
	if !qconn.ConnectionState().TLS.DidResume {
		_ = qconn.CloseWithError(0, "")
		return nil, errWarmNoResume
	}
	qc := qconn
	stopCancel := context.AfterFunc(dctx, func() { _ = qc.CloseWithError(0, "") })
	qconn, pipe, err := openDirectRung3(dctx, qconn, false)
	if !stopCancel() || err != nil {
		if pipe != nil {
			_ = pipe.Close()
		}
		if qconn != nil {
			_ = qconn.CloseWithError(0, "")
		}
		if qc != qconn {
			_ = qc.CloseWithError(0, "")
		}
		if err != nil {
			return nil, err
		}
		return nil, dctx.Err()
	}
	_ = pipe.SetDeadline(time.Time{})
	return pipe, nil
}

// warmTicketRace dials every candidate in cands concurrently via warmTicketDial
// and returns the first winner, canceling the remaining dials and closing any
// late-arriving losers so no QUIC connection leaks. Returns nil when every
// candidate fails.
func warmTicketRace(ctx context.Context, udp *udpTransport, cands []link.Candidate, hostPub ed25519.PublicKey, flags byte, cache *ticketCache, allow0RTT bool, timeout time.Duration) *warmTicketWin {
	if len(cands) == 0 || udp == nil || udp.quicTransport() == nil {
		return nil
	}
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan *warmTicketWin, len(cands))
	for _, c := range cands {
		go func(c link.Candidate) {
			dialStart := time.Now()
			pipe, err := warmTicketDial(rctx, udp, c, hostPub, flags, cache, allow0RTT, timeout)
			if err != nil {
				ch <- nil
				return
			}
			ch <- &warmTicketWin{cand: c, pipe: pipe, rtt: clampRTT(time.Since(dialStart))}
		}(c)
	}
	var first *warmTicketWin
	for range len(cands) {
		w := <-ch
		if w == nil {
			continue
		}
		if first == nil {
			first = w
			cancel() // stop the remaining candidates once one wins
			continue
		}
		_ = w.pipe.Close()
	}
	return first
}
