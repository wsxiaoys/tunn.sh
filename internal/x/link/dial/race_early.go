package dial

import (
	"context"
	"crypto/ed25519"
	"net"
	"time"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/netiface"
)

// earlyDirectRace races the cached candidates for one punch token, gated on
// seen (the node's direct PunchPing, proof both pinholes are open) so the dial
// starts with no QUIC Initial PTO loss. Only the candidate matching the
// PunchPing's source address (or that source address itself when the cached
// port drifted) is eligible for 0-RTT DialEarly: DialEarly returns before any
// peer packet arrives, so enabling it on unverified candidates (such as a
// remote node's unreachable private LAN IPs) would let a blackhole false-win
// and cancel the live WAN dial. Unverified candidates still race in 1-RTT.
// It returns the first winner, closing the losers; losers and losing
// candidates are torn down on return. It is isolated from the runner's main
// race state (chosen/attempts) because it may complete before run()
// decides whether to race at all.
func (r *runner) earlyDirectRace(ctx context.Context, cands []link.Candidate, pub ed25519.PublicKey, tok string, seen <-chan net.Addr) *winner {
	return r.earlyDirectRaceFlags(ctx, cands, pub, tok, r.directFlags(), seen)
}

func (r *runner) earlyDirectRaceFlags(ctx context.Context, cands []link.Candidate, pub ed25519.PublicKey, tok string, flags byte, seen <-chan net.Addr) *winner {
	var from net.Addr
	select {
	case from = <-seen:
	case <-ctx.Done():
		return nil
	}
	if from != nil {
		// Preserve from on the shared punchWaiter channel so a subsequent race
		// can still learn it as a prflx candidate if this early race does not
		// win before PunchResp arrives.
		r.waiter.signalPunch(tok, from)
	}
	allow0RTT := !r.no0RTT.Load()
	targets := EarlyDirectTargets(cands, from, allow0RTT)
	if len(targets) == 0 {
		return nil
	}
	r.dbg("early punch from %v -> %d target(s) (0rtt=%v)", from, len(targets), allow0RTT)
	tlsx := r.directTLS(pub, tok, flags)
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan *winner, len(targets))
	for _, tg := range targets {
		go func(tg EarlyDirectTarget) {
			w, err := r.dialWinner(rctx, tg.Candidate, tg.Kind, tok, tlsx, nil, tg.Allow0RTT)
			if err != nil {
				ch <- nil
				return
			}
			ch <- w
		}(tg)
	}
	var first *winner
	for i := 0; i < len(targets); i++ {
		w := <-ch
		if w == nil {
			continue
		}
		if first == nil {
			first = w
			cancel() // stop the remaining candidates once one wins
			continue
		}
		_ = w.rw.Close()
	}
	return first
}

// EarlyDirectTarget is one candidate target produced by EarlyDirectTargets for
// an early PunchPing-gated direct dial.
type EarlyDirectTarget struct {
	Candidate link.Candidate
	Kind      string
	Allow0RTT bool
}

func directKindFor(c link.Candidate) string {
	if isLANHost(netiface.List(), c) {
		return "direct"
	}
	return "direct-wan"
}

// EarlyDirectTargets turns the cached/known candidates and the observed
// PunchPing source address into dial targets. Only the proven source address is
// allowed to use 0-RTT DialEarly; any other candidate stays on 1-RTT so an
// unreachable private LAN IP can never false-win over a live WAN srflx path.
// When from is a valid UDP address not present in cands, it is appended as a
// proven target eligible for 0-RTT (for example when the peer's NAT mapping
// rotated or a symmetric node punched back). When from is nil or invalid,
// 0-RTT is allowed only if exactly one candidate is present.
func EarlyDirectTargets(cands []link.Candidate, from net.Addr, allow0RTT bool) []EarlyDirectTarget {
	ap, hasFrom := validPrflxAddr(from)
	if !hasFrom {
		// Synthetic unit tests may signal nil; allow 0-RTT only when a single
		// candidate is present (no multi-candidate Happy-Eyeballs trap).
		use0RTT := allow0RTT && len(cands) == 1
		out := make([]EarlyDirectTarget, 0, len(cands))
		for _, c := range cands {
			out = append(out, EarlyDirectTarget{Candidate: c, Kind: directKindFor(c), Allow0RTT: use0RTT})
		}
		return out
	}
	var out []EarlyDirectTarget
	matched := false
	for _, c := range cands {
		cap, ok := candidateAddrPort(c)
		isProven := ok && cap == ap
		if isProven {
			matched = true
		}
		out = append(out, EarlyDirectTarget{
			Candidate: c,
			Kind:      directKindFor(c),
			Allow0RTT: allow0RTT && isProven,
		})
	}
	if !matched {
		// The node's PunchPing came from a live address/port not in the peer
		// cache (e.g. its NAT mapping rotated): dial that proven source in
		// 0-RTT alongside the cached 1-RTT candidates.
		proven := link.Candidate{Type: "srflx", Host: ap.Addr().String(), Port: int(ap.Port())}
		if isLocalCandidate(netiface.List(), proven) {
			proven.Type = "host"
		}
		out = append(out, EarlyDirectTarget{Candidate: proven, Kind: directKindFor(proven), Allow0RTT: allow0RTT})
	}
	return out
}

// drainEarlyWinner reads one still-pending early-race result (see learnPeer)
// after the relay has already answered, and closes the winner — it lost the
// race and can no longer be used. It reads exactly one result: every early-race
// goroutine sends its one outcome on a buffered channel, so this never blocks
// past that send. A nil channel is a no-op.
func drainEarlyWinner(ch <-chan *winner) {
	if ch == nil {
		return
	}
	if w := <-ch; w != nil {
		_ = w.rw.Close()
	}
}

func (r *runner) early0RTTTimeout() time.Duration {
	return 2 * r.wanWindow()
}

// guardEarly0RTT bounds how long an unsettled 0-RTT early winner may remain
// unconfirmed while the caller is already using it (resume mode, where the
// resume OPEN frame rides 0-RTT Flight 1). If neither the QUIC handshake nor
// earlyLink's 1-RTT rejection recovery completes within 2*wanWindow (enough for
// one PTO retransmit on a ~250ms transpacific link, while still catching a
// VPN/MTU blackhole that passes small PunchPings but drops QUIC handshake
// datagrams), it closes w.rw and disables 0-RTT for subsequent dials in this
// runner so resume redials cleanly instead of hanging for the full
// HandshakeTimeout / directPrefaceTimeout.
func (r *runner) guardEarly0RTT(ctx context.Context, w *winner) {
	if w == nil || w.handshakeDone == nil {
		return
	}
	win := r.early0RTTTimeout()
	go func() {
		t := time.NewTimer(win)
		defer t.Stop()
		select {
		case <-w.handshakeDone:
		case <-w.earlySettled:
		case <-ctx.Done():
		case <-t.C:
			r.no0RTT.Store(true)
			r.dbg("%s 0-RTT handshake did not settle within %s; falling back", w.kind, win)
			_ = w.rw.Close()
		}
	}()
}

// awaitEarly0RTT waits up to 2*wanWindow for an unsettled 0-RTT early winner to
// complete its QUIC handshake (or recover via 1-RTT) before handing it to a
// non-resume raw pipe, which cannot redial once OpenSSH starts reading/writing.
// On timeout it closes the dead link, disables 0-RTT for this runner, clears
// chosen, and returns false so run() falls straight through to race().
func (r *runner) awaitEarly0RTT(ctx context.Context, w *winner) bool {
	if w == nil || w.handshakeDone == nil {
		return true
	}
	win := r.early0RTTTimeout()
	t := time.NewTimer(win)
	defer t.Stop()
	select {
	case <-w.handshakeDone:
		return true
	case <-w.earlySettled:
		return true
	case <-ctx.Done():
		_ = w.rw.Close()
		if run := r.curRun.Load(); run != nil {
			run.chosen.Store(nil)
		}
		return false
	case <-t.C:
		r.no0RTT.Store(true)
		r.dbg("%s 0-RTT handshake did not settle within %s; falling back", w.kind, win)
		_ = w.rw.Close()
		if run := r.curRun.Load(); run != nil {
			run.chosen.Store(nil)
		}
		return false
	}
}
