package ping

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
)

// Connect plumbing for `tunn ping`: relay-authenticated punch signaling and the
// candidate race/dial primitives every route builds on.

// newToken is a one-time punch token (16 random bytes, hex).
func newToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(b[:])
}

// punched is one punch exchange's result: the node's candidates, the one-time
// token the caller must present on the direct leg, and the validated node host
// key line.
type punched struct {
	cands   []link.Candidate
	token   string
	hostKey string
}

// punch runs the relay-authenticated punch signaling for one direct route,
// minting a fresh one-time token (the node consumes a token per accepted direct
// session, so each route needs its own).
func (p *pinger) punch(ctx context.Context, srflx *link.Candidate) (punched, error) {
	return p.punchWithToken(ctx, newToken(), srflx)
}

// punchWithToken runs the punch signaling with a caller-supplied one-time token,
// so the caller can register its direct-path watcher and spray its probes at the
// known candidates before the relay's PunchResp returns.
func (p *pinger) punchWithToken(ctx context.Context, tok string, srflx *link.Candidate) (punched, error) {
	pch, err := p.transport.StartPunch(ctx)
	if err != nil {
		return punched{}, err
	}
	defer pch.Close()
	resp, err := pch.Exchange(link.PunchReq{Token: tok, Candidates: p.prober.CallerCandidates(srflx, p.srflx6)})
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
	if err := dial.ValidHostKey(resp.HostKey); err != nil {
		return punched{}, fmt.Errorf("punch host key: %w", err)
	}
	return punched{cands: resp.Candidates, token: tok, hostKey: resp.HostKey}, nil
}

// openDirect races every candidate to the node concurrently over QUIC,
// presenting the one-time token with DirectFlagDiag, and returns the first
// session whose ack accepts the diagnostic stream. Racing (rather than dialing
// in order) is what keeps an unreachable candidate from stalling the route: a
// LAN host that never answers no longer costs the next candidate a full dial
// timeout.
func (p *pinger) openDirect(ctx context.Context, cands []link.Candidate, token, hostKey string, timeout time.Duration) (*liveDiag, error) {
	targets := make([]dial.ProbeTarget, 0, len(cands))
	for _, c := range cands {
		targets = append(targets, dial.ProbeTarget{
			Candidate: c,
			HostKey:   hostKey,
			Token:     token,
			Flags:     link.DirectFlagDiag,
			Detail:    net.JoinHostPort(c.Host, strconv.Itoa(c.Port)),
			Timeout:   timeout,
		})
	}
	live, _, err := p.raceCandidates(ctx, targets)
	return live, err
}

// openTicketDirect races every candidate to the node over QUIC with a
// ticket-only SNI (no punch token) and Allow0RTT, resuming a cached TLS session
// in 0-RTT. It is the warm LAN start: the node serves the diagnostic stream only
// when a valid session ticket resumed, so a miss — no ticket, a rotated ticket
// key, an old node — fails fast and the caller falls back to the cold path.
func (p *pinger) openTicketDirect(ctx context.Context, cands []link.Candidate, hostKey string, timeout time.Duration) (*liveDiag, string, error) {
	targets := make([]dial.ProbeTarget, 0, len(cands))
	for _, c := range cands {
		targets = append(targets, dial.ProbeTarget{
			Candidate:  c,
			HostKey:    hostKey,
			Flags:      link.DirectFlagDiag,
			Detail:     net.JoinHostPort(c.Host, strconv.Itoa(c.Port)),
			Timeout:    timeout,
			Allow0RTT:  true,
			TicketOnly: true,
		})
	}
	return p.raceCandidates(ctx, targets)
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
// peer that rejects DirectFlagDiag rejects it on every candidate. When every
// candidate fails, the deepest phase stall is returned rather than an arbitrary
// loser's abort.
func (p *pinger) raceCandidates(ctx context.Context, targets []dial.ProbeTarget) (*liveDiag, string, error) {
	if p.dialCandidateFn == nil && (p.prober == nil || !p.prober.Ready()) {
		return nil, "", errors.New("no direct transport")
	}
	if len(targets) == 0 {
		return nil, "", errors.New("no candidates")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	finishGuards := dial.BeginProbeRace(targets)
	defer finishGuards()
	ch := make(chan raceResult, len(targets))
	for _, tg := range targets {
		go func(tg dial.ProbeTarget) {
			live, err := p.dialCandidateTarget(ctx, tg, tg.Detail)
			if err == nil && live != nil {
				live.amp = tg.Amp
			}
			ch <- raceResult{live: live, detail: tg.Detail, err: err}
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
		bestErr = dial.BetterProbeError(bestErr, r.err)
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

// dialCandidate opens one QUIC connection to a candidate, pins the node's host
// key, exchanges the rung-3 handshake (which carries the token and
// DirectFlagDiag) and returns the diagnostic session.
func (p *pinger) dialCandidate(ctx context.Context, c link.Candidate, token, hostKey string, timeout time.Duration, allow0RTT bool) (*liveDiag, error) {
	return p.dialCandidateTarget(ctx, dial.ProbeTarget{
		Candidate: c,
		HostKey:   hostKey,
		Token:     token,
		Flags:     link.DirectFlagDiag,
		Detail:    net.JoinHostPort(c.Host, strconv.Itoa(c.Port)),
		Timeout:   timeout,
		Allow0RTT: allow0RTT,
	}, "")
}

func (p *pinger) dialCandidateTarget(ctx context.Context, tg dial.ProbeTarget, detail string) (*liveDiag, error) {
	if p.dialCandidateFn != nil {
		return p.dialCandidateFn(ctx, tg, detail)
	}
	var dc *diag.Conn
	conn, err := p.prober.Dial(ctx, tg, func(c dial.ProbeConn) error {
		// QUIC OpenStreamSync is local: no STREAM frame goes on the wire until
		// the first write. Send a zero-byte diag ping now so the node's
		// AcceptStream(directPrefaceTimeout) completes and enters diag.Serve
		// immediately — otherwise waiting on measureMu behind a long relay run
		// (e.g. --count 32 or --bw) lets AcceptStream time out with
		// Application error 0x0. The round-trip also verifies a 0-RTT
		// candidate is actually reachable before reporting connect_ms.
		dc = diag.NewConn(c)
		_, err := dc.Ping(nil)
		return err
	})
	if err != nil {
		return nil, err
	}
	host := net.JoinHostPort(tg.Candidate.Host, strconv.Itoa(tg.Candidate.Port))
	return &liveDiag{c: dc, cand: host, close: conn.Close, deadline: conn.SetDeadline}, nil
}
