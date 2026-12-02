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

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/diag"
	"tunn.sh/internal/netiface"
	"tunn.sh/internal/netwin"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

// Connect plumbing for `tunn ping`: the shared UDP socket and its STUN
// client view, the relay-authenticated punch signaling, and the candidate
// race/dial primitives every route builds on.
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
			if tok == "" || !p.waiter.signalPunch(tok, addr) {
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
		case p.stunCh <- stun.Datagram{Data: cb, Addr: addr}:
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

// stunServer resolves one STUN server: the explicit value, else the environment
// variable env, else the derived default — a relay-host default for the primary,
// a public fallback for the secondary. It delegates to internal/stun so the ping
// shares the node's and `tunn dial`'s derivation.
func (p *pinger) stunServer(explicit, env string) string {
	host, _ := splitRelay(p.cfg.Relay)
	return stun.Server(explicit, env, host)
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
			live, err := p.dialCandidate(ctx, tg.cand, tg.token, tg.tlsx, tg.timeout, tg.allow0RTT, tg.relay)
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
func (p *pinger) dialCandidate(ctx context.Context, c proto.Candidate, token string, tlsx *tls.Config, timeout time.Duration, allow0RTT, relay bool) (*liveDiag, error) {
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
	// Bound the stream setup + warmup ping by dctx (not only the parent ctx):
	// DialEarly (allow0RTT) returns before any packet arrives from the peer, so
	// a blackholed 0-RTT candidate would otherwise hang for the full
	// prefaceTimeout (5s) instead of honoring timeout (e.g. warmLanTimeout 300ms).
	dialDeadline := time.Now().Add(prefaceTimeout)
	if dl, ok := dctx.Deadline(); ok && dl.Before(dialDeadline) {
		dialDeadline = dl
	}
	// If another candidate wins or timeout elapses while this one is blocked in
	// the preface (WriteDirectHello / ReadDirectAck), close qconn immediately
	// so drainRaces does not wait out prefaceTimeout.
	stopCancel := context.AfterFunc(dctx, func() { _ = qconn.CloseWithError(0, "") })
	if directRung3(qconn, tlsx) {
		// Rung 3: the TLS handshake carried the token and DirectFlagDiag, so
		// the node already routed the stream to its diagnostic handler; open it
		// with no preface. A rejected 0-RTT attempt falls back to the 1-RTT
		// connection (see openDirectRung3).
		var pipe *quicPipe
		qconn, pipe, err = openDirectRung3(dctx, qconn, allow0RTT && tlsx.ClientSessionCache != nil)
		if err != nil {
			stopCancel()
			_ = qconn.CloseWithError(0, "")
			return nil, err
		}
		stopCancel()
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
				stopPipe()
				_ = pipe.Close()
				return nil, err
			}
			flags, err := proto.ReadDirectAck(pipe)
			if err != nil {
				stopPipe()
				_ = pipe.Close()
				return nil, err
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
			stopPipe()
			_ = pipe.Close()
			return nil, err
		}
		_ = pipe.SetDeadline(time.Time{})
		if !stopPipe() {
			_ = pipe.Close()
			return nil, dctx.Err()
		}
		return &liveDiag{c: dc, cand: host, close: pipe.Close, deadline: pipe.SetDeadline}, nil
	}
	st, err := qconn.OpenStreamSync(dctx)
	if err != nil {
		stopCancel()
		_ = qconn.CloseWithError(0, "")
		return nil, err
	}
	_ = st.SetDeadline(dialDeadline)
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
