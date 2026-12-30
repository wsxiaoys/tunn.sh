package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
)

// launchHappyEyeballs launches cands with an RFC 8305-style IPv6 head start:
// when cands contains both IPv6 and IPv4 addresses, IPv6 starts immediately and
// IPv4 waits up to happyEyeballsDelay, canceling the stagger immediately if all
// IPv6 probes finish early or ctx cancels. Single-family lists have zero
// stagger.
//
// launch is called for each candidate; when done is non-nil (IPv6 in a mixed
// list), launch must invoke done() when the probe finishes. onV4Cancel, if
// non-nil, runs when ctx cancels before IPv4 launches. When cnt is non-nil, the
// stagger goroutine is accounted for in cnt.
func launchHappyEyeballs(
	ctx context.Context,
	cands []link.Candidate,
	cnt *counter,
	launch func(c link.Candidate, done func()),
	onV4Cancel func(v4 []link.Candidate),
) {
	v6, v4 := splitByIPFamily(cands)
	if len(v6) == 0 || len(v4) == 0 {
		for _, c := range cands {
			launch(c, nil)
		}
		return
	}
	var v6WG sync.WaitGroup
	v6Done := make(chan struct{})
	for _, c := range v6 {
		v6WG.Add(1)
		launch(c, v6WG.Done)
	}
	go func() {
		v6WG.Wait()
		close(v6Done)
	}()
	if cnt != nil {
		cnt.launch()
	}
	go func() {
		if cnt != nil {
			defer cnt.finish()
		}
		if !waitHappyEyeballs(ctx, v6Done, happyEyeballsDelay) {
			if onV4Cancel != nil {
				onV4Cancel(v4)
			}
			return
		}
		for _, c := range v4 {
			launch(c, nil)
		}
	}()
}

// launchWANDirect launches direct-wan probes for cands. When cands contains
// both IPv6 and IPv4 addresses, IPv6 starts immediately and IPv4 waits up to
// happyEyeballsDelay, canceling the stagger immediately if all IPv6 probes
// finish early or ctx cancels. Single-family lists have zero stagger.
func (r *runner) launchWANDirect(ctx context.Context, cands []link.Candidate, ch chan<- *winner, token string, tlsx *tls.Config, cnt *counter, run *raceRun, stages ...*stageTracker) {
	v6, v4 := splitByIPFamily(cands)
	mixed := len(v6) > 0 && len(v4) > 0
	if mixed {
		for _, st := range stages {
			st.add()
		}
	}
	var staggerDoneOnce sync.Once
	finishStagger := func() {
		if !mixed {
			return
		}
		staggerDoneOnce.Do(func() {
			for _, st := range stages {
				st.finish()
			}
		})
	}
	v4Launched := 0
	launchHappyEyeballs(ctx, cands, cnt, func(c link.Candidate, done func()) {
		if done == nil && mixed {
			v4Launched++
			if v4Launched == len(v4) {
				defer finishStagger()
			}
		}
		if done == nil && run.chosen.Load() != nil {
			return
		}
		actx, acancel := context.WithTimeout(ctx, candidateDialTimeout)
		a := run.register(acancel)
		if cnt != nil {
			cnt.launch()
		}
		for _, st := range stages {
			st.add()
		}
		go func() {
			if done != nil {
				defer done()
			}
			for _, st := range stages {
				defer st.finish()
			}
			r.probeQUIC(actx, a, c, "direct-wan", ch, token, tlsx, false, cnt, run)
		}()
	}, func(_ []link.Candidate) {
		finishStagger()
	})
}

// launchProbeOpts dials a single direct candidate with an explicit timeout and
// 0-RTT policy. A peer-relay host candidate uses lanDialTimeout (a same-LAN R
// answers in milliseconds); a peer-relay leg may use allow0RTT so a cached
// session ticket resumes.
func (r *runner) launchProbeOpts(ctx context.Context, c link.Candidate, kind string, ch chan<- *winner, token string, tlsx *tls.Config, timeout time.Duration, allow0RTT bool, cnt *counter, run *raceRun, stages ...*stageTracker) {
	actx, acancel := context.WithTimeout(ctx, timeout)
	a := run.register(acancel)
	if cnt != nil {
		cnt.launch()
	}
	for _, st := range stages {
		st.add()
	}
	go func() {
		for _, st := range stages {
			defer st.finish()
		}
		r.probeQUIC(actx, a, c, kind, ch, token, tlsx, allow0RTT, cnt, run)
	}()
}

func (r *runner) launchProbeStages(ctx context.Context, c link.Candidate, kind string, ch chan<- *winner, token string, tlsx *tls.Config, cnt *counter, run *raceRun, stages ...*stageTracker) {
	r.launchProbeOpts(ctx, c, kind, ch, token, tlsx, candidateDialTimeout, false, cnt, run, stages...)
}

// dialQUIC opens a QUIC connection to one candidate, using the runner's
// transport unless a test injected dialFn. When allow0RTT is true AND tlsx
// carries a client session cache (see pinTLSDirectCached) it uses DialEarly,
// so a cached ticket resumes in 0-RTT. Unverified candidates (e.g. LAN host
// addresses raced in r.race) pass allow0RTT=false: DialEarly returns before
// any packet arrives from the peer, so a blackhole IP would otherwise falsely
// "win" the race and cancel working WAN/relay legs. Plain Dial still mints and
// saves the session ticket via ClientSessionCache when the handshake succeeds.
func (r *runner) dialQUIC(ctx context.Context, addr net.Addr, tlsx *tls.Config, qc *quic.Config, allow0RTT bool) (*quic.Conn, error) {
	if r.dialFn != nil {
		return r.dialFn(ctx, addr, tlsx, qc)
	}
	return r.udpTransport.dialQUIC(ctx, addr, tlsx, qc, allow0RTT)
}

// probeQUIC opens a QUIC connection to one candidate, pins the node's host key,
// exchanges the rung-2 preface (which carries the punch token), and offers the
// stream as a winner.
func (r *runner) probeQUIC(ctx context.Context, a *attempt, c link.Candidate, kind string, ch chan<- *winner, token string, tlsx *tls.Config, allow0RTT bool, cnt *counter, run *raceRun) {
	if cnt != nil {
		defer cnt.finish()
	}
	w, err := r.dialWinner(ctx, c, kind, token, tlsx, func(qc *quic.Conn) { a.quic.Store(qc) }, allow0RTT)
	if err != nil {
		if !(errors.Is(err, context.Canceled) && (ctx.Err() != nil || (run != nil && run.chosen.Load() != nil))) {
			r.dbg("probe %s: %v", c.Host, err)
		}
		return
	}
	if run != nil && run.acceptDirect != nil && !run.acceptDirect(w) {
		run.rejected.Add(1)
		r.dbg("upgrade: rejected %s (%s, cand=%s)", kind, c.Host, w.rtt)
		w.close()
		return
	}
	if run.chosen.Load() != nil {
		w.close()
		return
	}
	if !run.claimWinner(a, w, ch) {
		w.close()
		return
	}
}

// dialWinner dials one candidate over QUIC, pins the node's host key, exchanges
// the direct-link preface, and returns the ready winner. On a rung-3 leg the
// handshake IS the connect (the token and flags ride the TLS ClientHello), so its
// duration is the path's direct RTT sample; on rung 2 the preface round trip is.
// onConn, when non-nil, receives the raw QUIC connection as soon as the handshake
// completes, so a caller racing many candidates can tear down a loser still
// blocked in the preface. Callers own the returned winner and must close it on a
// loss.
func (r *runner) dialWinner(ctx context.Context, c link.Candidate, kind, token string, tlsx *tls.Config, onConn func(*quic.Conn), allow0RTT bool) (*winner, error) {
	if (r.quicTransport() == nil && r.dialFn == nil) || tlsx == nil {
		return nil, errors.New("no transport")
	}
	addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
	if err != nil {
		return nil, err
	}
	// dialStart marks the start of the QUIC handshake. On a rung-3 direct leg
	// the handshake IS the connect — the token and flags ride it — so its
	// duration is the path's direct RTT sample (≈1 RTT), directly comparable to
	// the live relay's 1-RTT resume PING/PONG.
	dialStart := time.Now()
	qconn, err := r.dialQUIC(ctx, addr, tlsx, quicConfig(), allow0RTT)
	if err != nil {
		return nil, err
	}
	if onConn != nil {
		onConn(qconn)
	}
	// When dialing with a ticket-only SNI (off-relay fallback), listener/quic.go
	// only admits connections that resumed a cached TLS session (DidResume). If
	// the node rotated its ticket key or did not resume, close immediately so a
	// doomed connection cannot false-win a race before CONNECTION_CLOSE arrives.
	if _, isTicket := link.ParseDirectTicketSNI(tlsx.ServerName); isTicket {
		tlsState := qconn.ConnectionState().TLS
		if tlsState.HandshakeComplete && !tlsState.DidResume {
			_ = qconn.CloseWithError(0, "")
			return nil, errWarmNoResume
		}
	}
	// Rung 3: the node already authenticated the token during the TLS
	// handshake, so there is no preface to write. Extract the true 1-RTT sample
	// from quic-go connection stats (excluding pre-pinhole Initial PTO
	// retransmission waits), falling back to wall-clock elapsed only if stats
	// have not populated yet.
	dialElapsed := time.Since(dialStart)
	rtt := quicHandshakeRTT(qconn, dialElapsed)
	peerIP := peerIPFromAddr(addr)
	if r.exitMode {
		var hsLost uint64
		if qconn != nil && qconn.ConnectionState().TLS.HandshakeComplete {
			hsLost = qconn.ConnectionStats().PacketsLost
		}
		return &winner{kind: kind, qconn: qconn, rtt: rtt, peerIP: peerIP, handshakeLost: hsLost}, nil
	}
	qconn, pipe, err := openDirectRung3(ctx, qconn, allow0RTT && tlsx.ClientSessionCache != nil)
	if err != nil {
		_ = qconn.CloseWithError(0, "")
		return nil, err
	}
	w := &winner{kind: kind, rw: pipe, rtt: rtt, peerIP: peerIP}
	if !qconn.ConnectionState().TLS.HandshakeComplete {
		// A 0-RTT dial returns as soon as early data can be sent, so elapsed
		// time is not a latency sample. Defer route RTT reporting until this
		// winner is actually adopted as the active direct transport (see
		// bind0RTTRouteReport), so a losing or superseded 0-RTT dial never
		// overwrites the active route.
		w.rttPending = true
		w.dialStart = dialStart
		w.handshakeDone = qconn.HandshakeComplete()
		if pipe.early != nil {
			w.earlySettled = pipe.early.settledCh()
		}
	} else if qconn != nil {
		w.rtt = quicHandshakeRTT(qconn, time.Since(dialStart))
		w.handshakeLost = qconn.ConnectionStats().PacketsLost
	}
	return w, nil
}

// bind0RTTRouteReport binds deferred 0-RTT handshake-complete route reporting
// to an adopted active direct winner. Only if qp is still the active direct
// pipe, qconn is still its active connection, and pathController is still on
// pathDirect will the settled RTT be published or parked.
func (r *runner) bind0RTTRouteReport(w *winner, qp *quicPipe) {
	if w == nil || qp == nil || !w.rttPending || w.handshakeDone == nil {
		return
	}
	qconn := qp.activeConn()
	if qconn == nil {
		return
	}
	kind := w.kind
	dialStart := w.dialStart
	done := w.handshakeDone
	go func() {
		t := time.NewTimer(rttReportTimeout)
		defer t.Stop()
		select {
		case <-done:
			if qconn.Context().Err() != nil {
				return
			}
			if r.currentDirectPipe() != qp || qp.activeConn() != qconn {
				return
			}
			if p := r.pathCtrl.reportOrParkIfTier(&winner{kind: kind, rtt: quicHandshakeRTT(qconn, time.Since(dialStart))}, pathDirect); p != nil {
				r.emitRoute(p)
			}
		case <-qconn.Context().Done():
		case <-t.C:
		}
	}()
}

// openDirectRung3 opens the caller's first stream on a rung-3 direct
// connection. When the dial attempted 0-RTT and the node rejected it before the
// stream opened (quic.Err0RTTRejected), it falls back to the connection's 1-RTT
// side via quic.Conn.NextConnection — the same *Conn, handshake now complete —
// and opens the stream there, so a node that rotated its ticket key costs one
// extra RTT and never a failed dial. early reports whether the returned pipe
// must keep recovering rejections while it runs (a 0-RTT attempt that opened
// its stream before the rejection was known); see earlylink.go.
func openDirectRung3(ctx context.Context, qconn *quic.Conn, early bool) (*quic.Conn, *quicPipe, error) {
	open := func(c *quic.Conn) (*quic.Stream, error) {
		sctx, cancel := context.WithTimeout(ctx, prefaceTimeout)
		defer cancel()
		return c.OpenStreamSync(sctx)
	}
	st, err := open(qconn)
	if errors.Is(err, quic.Err0RTTRejected) {
		nc, nerr := qconn.NextConnection(ctx)
		if nerr != nil {
			return qconn, nil, nerr
		}
		qconn = nc
		st, err = open(qconn)
	}
	if err != nil {
		return qconn, nil, err
	}
	pipe := &quicPipe{st: st, conn: qconn}
	if early {
		pipe.early = newEarlyLink(st, qconn)
	}
	return qconn, pipe, nil
}

// quicHandshakeRTT extracts the end-to-end 1-RTT sample for a completed QUIC
// handshake from quic-go connection stats (excluding pre-pinhole / pre-pairing
// Initial PTO retransmission waits and Geneve bind latency), falling back to
// dialElapsed only when stats have not populated yet.
func quicHandshakeRTT(qconn *quic.Conn, dialElapsed time.Duration) time.Duration {
	if qconn != nil {
		st := qconn.ConnectionStats()
		switch {
		case st.MinRTT > 0:
			return st.MinRTT
		case st.LatestRTT > 0:
			return st.LatestRTT
		case st.SmoothedRTT > 0:
			return st.SmoothedRTT
		}
	}
	return clampRTT(dialElapsed)
}

// clampRTT ensures a completed round-trip measurement is strictly positive even
// when a coarse monotonic clock (e.g. Windows loopback) reports 0s.
func clampRTT(d time.Duration) time.Duration {
	if d <= 0 {
		return time.Nanosecond
	}
	return d
}

// ticketDirectRace dials the given host candidates with a ticket-only SNI (no
// punch token) and allow0RTT via warmTicketRace, resuming a cached TLS session
// in 0-RTT (or 1-RTT if the node resumed the session but rejected early data).
// It returns the first winner, closing the losers, or nil when every candidate
// fails. It is the warm LAN start for `tunn dial`: a hit beats the relay punch
// entirely, and a miss (no ticket, rotated key, old node, moved port) returns
// nil so the caller falls through to the cold start. It is isolated from the
// runner's main race state because it may complete before run() decides
// whether to race at all.
func (r *runner) ticketDirectRace(ctx context.Context, cands []link.Candidate, hostPub ed25519.PublicKey, flags byte, cache *ticketCache) *winner {
	w := warmTicketRace(ctx, &r.udpTransport, cands, hostPub, flags, cache, !r.no0RTT.Load(), 0)
	if w == nil {
		return nil
	}
	return &winner{kind: directKindFor(w.cand), rw: w.pipe, rtt: w.rtt}
}

func udpAddrPort(a net.Addr) (netip.AddrPort, bool) {
	ua, ok := a.(*net.UDPAddr)
	if !ok || ua == nil || ua.Port <= 0 {
		return netip.AddrPort{}, false
	}
	ip, ok := netip.AddrFromSlice(ua.IP)
	if !ok {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ip.Unmap(), uint16(ua.Port)), true
}

func candidateAddrPort(c link.Candidate) (netip.AddrPort, bool) {
	if c.Port <= 0 || c.Port > 65535 {
		return netip.AddrPort{}, false
	}
	ip, err := netip.ParseAddr(c.Host)
	if err != nil {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ip.Unmap(), uint16(c.Port)), true
}
