package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

// Connect plumbing for `tunn ping`: STUN NAT classification, relay-authenticated
// punch signaling, and the candidate race/dial primitives every route builds on.
// ── STUN ─────────────────────────────────────────────────────────────────────

// gatherNAT classifies the caller's IPv4 NAT and, when usable mappings are
// learned, returns its IPv4 and IPv6 srflx candidates. A disabled or failing
// STUN returns a best-effort class and no srflx (the LAN route is unaffected).
func (p *pinger) gatherNAT(ctx context.Context) (string, *proto.Candidate, *proto.Candidate) {
	relayHost, _ := splitRelay(p.cfg.Relay)
	primary, secondaries := stun.ResolveLegs(stun.LegsConfig{
		Primary:   p.cfg.StunPrimary,
		Secondary: p.cfg.StunSecondary,
		RelayHost: relayHost,
	})
	if disabledStun(primary) {
		return stun.NATDisabled, nil, nil
	}
	dual, srflx, srflx6, err := p.detectSTUNDual(ctx, primary, secondaries, stunGatherTimeout, v6StunGrace)
	if err != nil {
		if errors.Is(err, errStunResolve) {
			return stun.NATUnknown, nil, nil
		}
		return stun.NATStunTimeout, nil, nil
	}
	class := dual.V4.Class
	if class == "" {
		class = stun.NATUnknown
	}
	return class, srflx, srflx6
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
	resp, err := pch.Exchange(proto.PunchReq{Token: tok, Candidates: p.callerCandidates(srflx, p.srflx6)})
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

// openTicketDirect races every candidate to the node over QUIC with a
// ticket-only SNI (no punch token) and allow0RTT, resuming a cached TLS session
// in 0-RTT. It is the warm LAN start: the node serves the diagnostic stream only
// when a valid session ticket resumed (see handleQUIC3), so a miss — no ticket,
// a rotated ticket key, an old node — fails fast and the caller falls back to
// the cold path.
func (p *pinger) openTicketDirect(ctx context.Context, cands []proto.Candidate, tlsx *tls.Config, timeout time.Duration) (*liveDiag, string, error) {
	targets := make([]dialTarget, 0, len(cands))
	for _, c := range cands {
		targets = append(targets, dialTarget{
			cand: c, tlsx: tlsx,
			detail: net.JoinHostPort(c.Host, strconv.Itoa(c.Port)), timeout: timeout, allow0RTT: true,
		})
	}
	return p.raceCandidates(ctx, targets)
}

// dialTarget is one candidate to race: where to dial, the one-time token and
// pinned TLS config to present, the detail an ok session reports, and the
// per-candidate dial timeout. allow0RTT uses QUIC DialEarly (a cached ticket
// resumes and the caller's first byte rides 0-RTT); it must be true only for a
// path whose liveness is already proven (a direct PunchPing, or a warm
// ticket-only dial with a cached session), never for an unverified candidate
// (DialEarly returns before any peer packet arrives).
type dialTarget struct {
	cand      proto.Candidate
	token     string
	tlsx      *tls.Config
	detail    string
	timeout   time.Duration
	allow0RTT bool
	// relay marks an in-room peer-relay leg (A → R): after a rung-3 stream
	// opens, R writes the partner B's DirectAck once both legs pair, and the
	// caller must read it before the diagnostic exchange.
	relay bool
}

// raceResult is one raced dial's outcome.
type raceResult struct {
	live   *liveDiag
	detail string
	err    error
}

// dialPhase orders how far a candidate dial progressed before failing, so
// raceCandidates surfaces the deepest stall rather than an arbitrary loser's
// abort (such as an unreachable LAN host candidate timing out after a WAN
// candidate already connected and failed in pairing or diagnostics).
type dialPhase int

const (
	phaseCanceled dialPhase = iota
	phaseConnect            // QUIC + TLS handshake to the peer or relay R
	phasePair               // peer-relay leg-open + DirectAck (waiting for R to pair A and B)
	phaseDiag               // warmup diag.Ping to the target B
)

// dialPhaseError attributes a candidate dial failure to the phase that ended it
// and distinguishes our own per-candidate budget expiring (timeout=true) from a
// peer refusal/disconnect (timeout=false) or parent cancellation.
type dialPhaseError struct {
	phase   dialPhase
	relay   bool
	detail  string // e.g. "via relay-1" for peer-relay, "" for direct
	timeout bool
	err     error
}

func (e *dialPhaseError) Error() string {
	prefix := ""
	if e.relay && e.detail != "" {
		prefix = e.detail + ": "
	}
	switch e.phase {
	case phaseConnect:
		if e.relay {
			if e.timeout {
				return prefix + "connecting to peer relay: timeout"
			}
			return prefix + "connecting to peer relay: " + e.err.Error()
		}
		if e.timeout {
			return "connect timeout"
		}
		return e.err.Error()
	case phasePair:
		if e.timeout {
			return prefix + "waiting for relay pairing: timeout"
		}
		return prefix + "relay pairing: " + e.err.Error()
	case phaseDiag:
		if e.relay {
			if e.timeout {
				return prefix + "target diag probe: timeout"
			}
			return prefix + "target diag probe: " + e.err.Error()
		}
		if e.timeout {
			return "diag probe: timeout"
		}
		return "diag probe: " + e.err.Error()
	default:
		if e.err != nil {
			return e.err.Error()
		}
		return "canceled"
	}
}

func (e *dialPhaseError) Unwrap() error { return e.err }

func isDialTimeout(ctx, dctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if errors.Is(dctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func wrapDialError(ctx, dctx context.Context, phase dialPhase, relay bool, detail string, err error) error {
	if errors.Is(err, errUnsupported) {
		return err
	}
	if ctx.Err() != nil {
		return &dialPhaseError{phase: phaseCanceled, relay: relay, detail: detail, err: ctx.Err()}
	}
	if isDialTimeout(ctx, dctx, err) {
		return &dialPhaseError{phase: phase, relay: relay, detail: detail, timeout: true, err: context.DeadlineExceeded}
	}
	return &dialPhaseError{phase: phase, relay: relay, detail: detail, err: err}
}

func raceErrorRank(err error) (phase dialPhase, nonTimeout bool) {
	if err == nil {
		return phaseCanceled, false
	}
	var pe *dialPhaseError
	if errors.As(err, &pe) {
		return pe.phase, !pe.timeout
	}
	if errors.Is(err, context.Canceled) {
		return phaseCanceled, false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return phaseConnect, false
	}
	return phaseConnect, true
}

// betterRaceError picks the more informative failure between two losing
// candidates: the deeper phase reached always wins (diag > pairing > connect >
// canceled), and within the same phase a peer refusal/error beats a timeout.
func betterRaceError(best, next error) error {
	if best == nil {
		return next
	}
	if next == nil {
		return best
	}
	bp, bnt := raceErrorRank(best)
	np, nnt := raceErrorRank(next)
	if np != bp {
		if np > bp {
			return next
		}
		return best
	}
	if nnt && !bnt {
		return next
	}
	return best
}

// raceCandidates dials every target concurrently and returns the first ready
// session. On a win (or an unsupported peer) it cancels the remaining dials and
// drains their results, closing any late-arriving loser session so a race never
// leaks a connection. errUnsupported from any candidate is surfaced as-is: a
// peer that rejects DirectFlagDiag rejects it on every candidate. When every
// candidate fails, the deepest phase stall is returned rather than an arbitrary
// loser's abort.
func (p *pinger) raceCandidates(ctx context.Context, targets []dialTarget) (*liveDiag, string, error) {
	if p.quicTransport() == nil {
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
			errDetail := ""
			if tg.relay {
				errDetail = tg.detail
			}
			live, err := p.dialCandidateDetail(ctx, tg.cand, tg.token, tg.tlsx, tg.timeout, tg.allow0RTT, tg.relay, errDetail)
			ch <- raceResult{live: live, detail: tg.detail, err: err}
		}(tg)
	}
	var bestErr error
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
		bestErr = betterRaceError(bestErr, r.err)
	}
	if bestErr == nil {
		bestErr = errors.New("no candidates")
	}
	return nil, "", bestErr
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
func (p *pinger) dialCandidate(ctx context.Context, c proto.Candidate, token string, tlsx *tls.Config, timeout time.Duration, allow0RTT, relay bool) (*liveDiag, error) {
	return p.dialCandidateDetail(ctx, c, token, tlsx, timeout, allow0RTT, relay, "")
}

func (p *pinger) dialCandidateDetail(ctx context.Context, c proto.Candidate, token string, tlsx *tls.Config, timeout time.Duration, allow0RTT, relay bool, detail string) (*liveDiag, error) {
	if p.quicTransport() == nil || tlsx == nil {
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
		return nil, wrapDialError(ctx, dctx, phaseConnect, relay, detail, err)
	}
	// Bound the stream setup + warmup ping by dctx (not only the parent ctx):
	// DialEarly (allow0RTT) returns before any packet arrives from the peer, so
	// a blackholed 0-RTT candidate would otherwise hang for the full
	// prefaceTimeout (5s) instead of honoring timeout (e.g. warmLanTimeout 300ms).
	dialDeadline := time.Now().Add(prefaceTimeout)
	if dl, ok := dctx.Deadline(); ok && dl.Before(dialDeadline) {
		dialDeadline = dl
	}
	// If another candidate wins or timeout elapses while this one is blocked
	// opening the stream or awaiting the ack, close the dialed conn immediately
	// so drainRaces does not wait out prefaceTimeout. Bind qc into a local so
	// the closure closes this conn deterministically instead of reading qconn,
	// which openDirectRung3 below reassigns.
	qc := qconn
	stopCancel := context.AfterFunc(dctx, func() { _ = qc.CloseWithError(0, "") })
	// Rung 3: the TLS handshake carried the token and DirectFlagDiag, so
	// the node already routed the stream to its diagnostic handler; open it
	// with no preface. A rejected 0-RTT attempt falls back to the 1-RTT
	// connection (see openDirectRung3).
	var pipe *quicPipe
	qconn, pipe, err = openDirectRung3(dctx, qconn, allow0RTT && tlsx.ClientSessionCache != nil)
	if err != nil {
		stopCancel()
		// openDirectRung3 may have swapped in a 1-RTT conn before failing;
		// close both it and the original dial conn so neither leaks.
		_ = qconn.CloseWithError(0, "")
		if qc != qconn {
			_ = qc.CloseWithError(0, "")
		}
		return nil, wrapDialError(ctx, dctx, phaseConnect, relay, detail, err)
	}
	stopCancel()
	// pipe is never reassigned after openDirectRung3, so capturing it here is race-free.
	stopPipe := context.AfterFunc(dctx, func() { _ = pipe.Close() })
	if relay {
		// A rung-3 peer-relay leg: write the one-byte leg-open marker so R
		// accepts the stream, then read the partner B's DirectAck, which R
		// writes once both legs attach to the slot. Reading it proves the
		// pairing end-to-end and clears it off the session stream. The ack
		// carries B's flags, so a clear diag bit means B does not serve
		// diagnostics.
		_ = pipe.SetDeadline(dialDeadline)
		if err := proto.WriteRelayLegOpen(pipe); err != nil {
			hsDone := pipe.handshakeComplete()
			stopPipe()
			_ = pipe.Close()
			phase := phasePair
			if !hsDone {
				phase = phaseConnect
			}
			return nil, wrapDialError(ctx, dctx, phase, relay, detail, err)
		}
		flags, err := proto.ReadDirectAck(pipe)
		if err != nil {
			hsDone := pipe.handshakeComplete()
			stopPipe()
			_ = pipe.Close()
			phase := phasePair
			if !hsDone {
				phase = phaseConnect
			}
			return nil, wrapDialError(ctx, dctx, phase, relay, detail, err)
		}
		if flags&proto.DirectFlagDiag == 0 {
			stopPipe()
			_ = pipe.Close()
			return nil, fmt.Errorf("%w: the node does not serve diagnostics", errUnsupported)
		}
	}
	// QUIC OpenStreamSync is local: no STREAM frame goes on the wire until
	// the first write. Send a zero-byte diag ping now so the node's
	// AcceptStream(directPrefaceTimeout) completes and enters diag.Serve
	// immediately — otherwise waiting on measureMu behind a long relay run
	// (e.g. --count 32 or --bw) lets AcceptStream time out with
	// Application error 0x0. The round-trip also verifies a 0-RTT
	// candidate is actually reachable before reporting connect_ms.
	dc := diag.NewConn(pipe)
	_ = pipe.SetDeadline(dialDeadline)
	if _, err := dc.Ping(nil); err != nil {
		hsDone := pipe.handshakeComplete()
		stopPipe()
		_ = pipe.Close()
		phase := phaseDiag
		if !hsDone {
			phase = phaseConnect
		}
		return nil, wrapDialError(ctx, dctx, phase, relay, detail, err)
	}
	_ = pipe.SetDeadline(time.Time{})
	if !stopPipe() {
		_ = pipe.Close()
		return nil, wrapDialError(ctx, dctx, phaseDiag, relay, detail, dctx.Err())
	}
	return &liveDiag{c: dc, cand: host, close: pipe.Close, deadline: pipe.SetDeadline}, nil
}
