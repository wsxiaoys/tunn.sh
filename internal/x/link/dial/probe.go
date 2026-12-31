package dial

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/geneve"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/stun"
)

// Route-probing timeouts shared with internal/device/ping so diagnostic probes
// use the exact same per-candidate budgets as live dialing.
const (
	// WarmLANTimeout bounds a warm ticket-only 0-RTT LAN dial.
	WarmLANTimeout = warmLanTimeout
	// LANDialTimeout bounds one LAN (host-candidate) dial.
	LANDialTimeout = lanDialTimeout
	// WANDialTimeout bounds one WAN (srflx/public-host) candidate dial.
	WANDialTimeout = candidateDialTimeout
)

// ProberConfig configures a Prober for active route and NAT probing (used by
// internal/device/ping).
type ProberConfig struct {
	Relay           string          // relay ssh host (or host:port): "tunn.sh"
	StunPrimary     string          // STUN mapping server; "" derives from Relay, "off" disables
	StunSecondary   string          // second STUN server for symmetric-NAT detection
	Cache           link.CacheStore // optional shared cache store for TLS tickets and NAT hints (nil disables)
	NetMonitor      link.NetMonitor // optional network monitor for NAT cache fingerprinting (nil falls back to netiface)
	Disable0RTT     bool            // disable 0-RTT TLS session-ticket caching
	DisableNATCache bool            // disable reading/writing the shared NAT cache
	ListenUDP       func(network, addr string) (net.PacketConn, error)
	SocketControl   func(network, address string, c syscall.RawConn) error

	// Optional test seams (nil in production).
	NewSocket   func() (net.PacketConn, error)
	HasPublicV6 func() bool
	HasLocalV6  func() bool
}

// ProbeConn is one established direct or peer-relay QUIC stream returned by
// Prober.Dial.
type ProbeConn interface {
	io.ReadWriteCloser
	SetDeadline(time.Time) error
}

// ProbeTarget describes one candidate to dial via Prober.Dial.
type ProbeTarget struct {
	Candidate  link.Candidate
	HostKey    string        // authorized_keys line pinned by the direct TLS handshake
	Token      string        // one-time punch token (empty when TicketOnly is true)
	Flags      byte          // direct-leg flags (e.g. link.DirectFlagDiag)
	Detail     string        // endpoint label reported on success/error (e.g. "host:port", "via relay-1")
	Timeout    time.Duration // per-candidate dial budget
	Allow0RTT  bool          // permit QUIC DialEarly when a cached ticket exists
	TicketOnly bool          // warm ticket-only 0-RTT dial (no punch token)
	Amp        bool          // true when this peer-relay target is an amp relay

	// Unexported peer-relay fields populated by Prober.PeerRelayTargets.
	relay     bool
	vni       uint32
	bindToken string
	tlsx      *tls.Config
	guard     *peerRelayUnbindGuard
}

// Prober is the narrow route/NAT probe seam exposed to internal/device/ping.
// It owns the caller's UDP socket, STUN gather/classification, QUIC and
// Geneve peer-relay dialing, direct TLS pinning + 0-RTT ticket cache, and
// candidate selection/ordering, keeping those transport internals inside
// internal/x/link/dial.
type Prober struct {
	cfg    ProberConfig
	udp    udpTransport
	waiter punchWaiter
}

// NewProber constructs a Prober from cfg. Call Init before probing and Close
// when done.
func NewProber(cfg ProberConfig) *Prober {
	return &Prober{
		cfg: cfg,
		udp: udpTransport{
			newSocket:     cfg.NewSocket,
			listenUDP:     cfg.ListenUDP,
			socketControl: cfg.SocketControl,
			hasPublicV6:   cfg.HasPublicV6,
			hasLocalV6:    cfg.HasLocalV6,
		},
	}
}

// Init opens the caller's UDP socket and starts the QUIC transport and
// non-QUIC demux reader.
func (p *Prober) Init(ctx context.Context) error {
	return p.udp.initUDP(ctx, &p.waiter)
}

// Close tears down the UDP socket and QUIC transport opened by Init.
func (p *Prober) Close() {
	p.udp.shutdownUDP()
}

// Ready reports whether the prober's direct QUIC transport is initialized.
func (p *Prober) Ready() bool {
	return p.udp.quicTransport() != nil
}

func (p *Prober) natCache() *natCache {
	if p.cfg.DisableNATCache || p.cfg.Cache == nil {
		return nil
	}
	return &natCache{store: p.cfg.Cache}
}

func (p *Prober) natFingerprint() string {
	if p != nil && p.cfg.NetMonitor != nil {
		return p.cfg.NetMonitor.Fingerprint()
	}
	return netiface.Fingerprint()
}

func (p *Prober) resolveStunLegs() (primary string, secondaries []string) {
	relayHost, _ := link.SplitRelayHostPort(p.cfg.Relay)
	return stun.ResolveLegs(stun.LegsConfig{
		Primary:   p.cfg.StunPrimary,
		Secondary: p.cfg.StunSecondary,
		RelayHost: relayHost,
	})
}

func (p *Prober) cachedNoHairpin() bool {
	cache := p.natCache()
	if cache == nil {
		return false
	}
	primary, secondaries := p.resolveStunLegs()
	if disabledStun(primary) {
		return false
	}
	key := natCacheKeyForLegs(p.natFingerprint(), primary, secondaries)
	cached, hit := cache.get(key, time.Now())
	return hit && cached.NoHairpin
}

// GatherNAT classifies the caller's IPv4 NAT and, when usable mappings are
// learned, returns its IPv4 and IPv6 srflx candidates. A disabled or failing
// STUN returns a best-effort class and no srflx (the LAN route is unaffected).
// It always probes live STUN legs without short-circuiting from the NAT cache,
// and refreshes the shared NAT cache entry while preserving any valid cached
// NoHairpin hint.
func (p *Prober) GatherNAT(ctx context.Context) (string, *link.Candidate, *link.Candidate) {
	primary, secondaries := p.resolveStunLegs()
	if disabledStun(primary) {
		return stun.NATDisabled, nil, nil
	}
	cache := p.natCache()
	var key string
	var cached natCacheEntry
	var hit bool
	if cache != nil {
		key = natCacheKeyForLegs(p.natFingerprint(), primary, secondaries)
		cached, hit = cache.get(key, time.Now())
	}
	wantV6 := p.udp.hasRoutedPublicIPv6()
	dual, srflx, srflx6, err := p.udp.detectSTUNDualWithV6(ctx, primary, secondaries, wantV6, stunGatherTimeout, v6StunGrace)
	if err != nil {
		if errors.Is(err, errStunResolve) || ctx.Err() != nil {
			return stun.NATUnknown, nil, nil
		}
		if cache != nil && errors.Is(err, context.DeadlineExceeded) {
			var v6FailedAt int64
			if wantV6 {
				v6FailedAt = time.Now().UnixNano()
			}
			cacheClassWithV6(cache, key, stun.NATStunTimeout, hit, cached, v6FailedAt)
		}
		return stun.NATStunTimeout, nil, nil
	}
	if cache != nil && canCacheNATClass(dual.V4) {
		var v6FailedAt int64
		if wantV6 && srflx6 == nil {
			v6FailedAt = time.Now().UnixNano()
		}
		cacheClassWithV6(cache, key, dual.V4.Class, hit, cached, v6FailedAt)
	}
	class := dual.V4.Class
	if class == "" {
		class = stun.NATUnknown
	}
	return class, srflx, srflx6
}

// CallerCandidates returns the caller's own candidates (host + optional IPv4
// and IPv6 srflx) to advertise in PunchReq / RelayReq.
func (p *Prober) CallerCandidates(srflx, srflx6 *link.Candidate) []link.Candidate {
	return p.udp.callerCandidates(srflx, srflx6)
}

// SelectLANCandidates filters cands to the non-public host candidates viable
// for a LAN direct probe.
func (p *Prober) SelectLANCandidates(cands []link.Candidate) []link.Candidate {
	return p.udp.prepareLANCandidates(cands)
}

// SelectWANCandidates filters cands to the srflx and public-unicast host
// candidates viable for a WAN probe, honoring any unexpired NoHairpin hint in
// the shared NAT cache.
func (p *Prober) SelectWANCandidates(ctx context.Context, cands []link.Candidate, ipv4PunchUsable bool, srflx *link.Candidate) []link.Candidate {
	return p.udp.prepareWANCandidates(ctx, cands, ipv4PunchUsable, srflx, p.cachedNoHairpin())
}

// OrderCandidates orders candidates by dial preference without mutating cands.
func OrderCandidates(cands []link.Candidate) []link.Candidate {
	return orderCandidates(cands)
}

// CanReversePunch reports whether a caller with the given NAT class and srflx
// mappings can receive a reverse punch from a symmetric-NAT node.
func CanReversePunch(callerClass string, srflx, srflx6 *link.Candidate) bool {
	return canReversePunch(callerClass, srflx, srflx6)
}

// ValidPrflxAddr validates a UDP peer-reflexive source address observed on a
// punch probe.
func ValidPrflxAddr(from net.Addr) (netip.AddrPort, bool) {
	return validPrflxAddr(from)
}

// ValidHostKey checks that hostKey is a valid ed25519 authorized_keys line.
func ValidHostKey(hostKey string) error {
	_, err := link.ParseEd25519HostKey(hostKey)
	return err
}

// HasCachedTicket reports whether the prober's shared TLS session-ticket cache
// holds a resumable ticket for the node identified by hostKey.
func (p *Prober) HasCachedTicket(hostKey string) bool {
	pub, err := link.ParseEd25519HostKey(hostKey)
	if err != nil {
		return false
	}
	return p.ticketCacheFor(pub).hasTicket()
}

// Spray sends UDP punch probes to cands for token over window to open the
// caller's own NAT pinhole / stateful firewall.
func (p *Prober) Spray(ctx context.Context, cands []link.Candidate, token string, window time.Duration) {
	p.udp.spray(ctx, cands, token, window)
}

// WatchPunch registers a watcher for incoming direct PunchPing probes matching
// token. Call UnwatchPunch when done.
func (p *Prober) WatchPunch(token string) <-chan net.Addr {
	return p.waiter.watchPunch(token)
}

// UnwatchPunch removes a watcher registered with WatchPunch.
func (p *Prober) UnwatchPunch(token string) {
	p.waiter.unwatchPunch(token)
}

// PeerRelayTargets expands up to maxPeerRelays in-room relay offers and up to
// maxPeerRelays amp relay offers into dialable ProbeTargets (matching live
// dial), filtering unreachable candidates and binding each offer's pinned TLS
// config, Geneve VNI/token, and shared per-offer unbind guard.
func (p *Prober) PeerRelayTargets(ctx context.Context, srflx *link.Candidate, offers []link.RelayOffer, flags byte, dbg func(string, ...any)) []ProbeTarget {
	offers = selectPeerRelayOffers(offers, nil)
	var targets []ProbeTarget
	for _, off := range offers {
		pub, err := link.ParseEd25519HostKey(off.TargetHostKey)
		if err != nil || off.VNI == 0 || off.VNI > link.GeneveMaxVNI || off.Token == "" || off.PunchToken == "" {
			continue
		}
		cache := p.ticketCacheFor(pub)
		tlsx := pinTLSDirectCached(pub, off.PunchToken, flags, cache)
		offerCands := p.udp.preparePeerRelayCandidates(ctx, off.Candidates)
		var guard *peerRelayUnbindGuard
		for _, c := range orderCandidates(offerCands) {
			timeout, ok := peerRelayTargetTimeoutOpts(srflx, offerCands, c, off.Amp, lanDialTimeout)
			if !ok {
				if dbg != nil {
					dbg("peer-relay %s: skipping unreachable %s candidate %s", off.Name, c.Type, c.Host)
				}
				continue
			}
			if guard == nil {
				guard = newProbePeerRelayUnbindGuard(&p.udp, off.VNI, off.Token)
			}
			targets = append(targets, ProbeTarget{
				Candidate: c,
				Token:     off.PunchToken,
				Flags:     flags,
				Detail:    "via " + off.Name,
				Timeout:   timeout,
				// Match runner.launchPeerRelayOpts: bindGeneve only proves A↔R,
				// not R↔B, so keep 0-RTT disabled while still attaching cache
				// on tlsx for 1-RTT TLS 1.3 session resumption.
				Allow0RTT: false,
				Amp:       off.Amp,
				relay:     true,
				vni:       off.VNI,
				bindToken: off.Token,
				tlsx:      tlsx,
				guard:     guard,
			})
		}
	}
	return targets
}

// BeginProbeRace holds a per-offer sentinel reference on each peer-relay
// target's unbind guard across a concurrent race over targets, preventing a
// fast-failing sibling from triggering GeneveUnbind before slower siblings
// begin dialing. Call the returned release function once every concurrent dial
// over targets has exited.
func BeginProbeRace(targets []ProbeTarget) func() {
	var guards []*peerRelayUnbindGuard
	for i := range targets {
		g := targets[i].guard
		if g == nil {
			continue
		}
		seen := false
		for _, prev := range guards {
			if prev == g {
				seen = true
				break
			}
		}
		if !seen {
			g.addAttempt()
			guards = append(guards, g)
		}
	}
	if len(guards) == 0 {
		return func() {}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			for _, g := range guards {
				g.doneAttempt()
			}
		})
	}
}

// Dial opens one direct or Geneve peer-relay QUIC stream to tg, runs the
// rung-3 handshake, and (when verify != nil) runs verify under the dial
// deadline to confirm reachability before returning the stream. Any error is
// wrapped with phase attribution suitable for BetterProbeError.
func (p *Prober) Dial(ctx context.Context, tg ProbeTarget, verify func(ProbeConn) error) (ProbeConn, error) {
	if p.udp.quicTransport() == nil {
		return nil, errors.New("no direct transport")
	}
	if tg.TicketOnly && !tg.relay {
		if tg.HostKey == "" {
			return nil, errors.New("no direct transport")
		}
		pub, err := link.ParseEd25519HostKey(tg.HostKey)
		if err != nil {
			return nil, fmt.Errorf("host key: %w", err)
		}
		dctx, cancel := context.WithTimeout(ctx, tg.Timeout)
		defer cancel()
		pipe, err := warmTicketDial(dctx, &p.udp, tg.Candidate, pub, tg.Flags, p.ticketCacheFor(pub), tg.Allow0RTT, 0)
		if err != nil {
			return nil, wrapDialError(ctx, dctx, phaseConnect, false, "", err)
		}
		return p.verifyProbePipe(ctx, dctx, pipe, false, "", verify)
	}
	tlsx := tg.tlsx
	if tlsx == nil && tg.HostKey != "" {
		pub, err := link.ParseEd25519HostKey(tg.HostKey)
		if err != nil {
			return nil, fmt.Errorf("host key: %w", err)
		}
		cache := p.ticketCacheFor(pub)
		tlsx = pinTLSDirectCached(pub, tg.Token, tg.Flags, cache)
	}
	if tlsx == nil {
		return nil, errors.New("no direct transport")
	}
	errDetail := ""
	if tg.relay {
		errDetail = tg.Detail
	}
	host := net.JoinHostPort(tg.Candidate.Host, strconv.Itoa(tg.Candidate.Port))
	addr, err := net.ResolveUDPAddr("udp", host)
	if err != nil {
		return nil, err
	}
	if tg.relay && tg.guard != nil {
		tg.guard.addAttempt()
		defer tg.guard.doneAttempt()
	}
	dctx, cancel := context.WithTimeout(ctx, tg.Timeout)
	defer cancel()

	var (
		qconn  *quic.Conn
		unbind func()
	)
	if tg.relay {
		ap, ok := geneve.UDPAddrPort(addr)
		if !ok {
			return nil, errors.New("invalid relay address")
		}
		bindCleanup, u, err := p.udp.bindGeneveGuarded(dctx, addr, ap, tg.vni, tg.bindToken, tg.guard)
		if err != nil {
			return nil, wrapDialError(ctx, dctx, phaseConnect, true, errDetail, err)
		}
		defer bindCleanup()
		unbind = u
		qconn, err = p.udp.dialRelayQUIC(dctx, geneve.NewAddr(ap, tg.vni), tlsx, relayQUICConfig(), tg.Allow0RTT)
		if err != nil {
			if unbind != nil {
				unbind()
			}
			return nil, wrapDialError(ctx, dctx, phasePair, true, errDetail, err)
		}
	} else {
		qconn, err = p.udp.dialQUIC(dctx, addr, tlsx, quicConfig(), tg.Allow0RTT)
		if err != nil {
			return nil, wrapDialError(ctx, dctx, phaseConnect, false, errDetail, err)
		}
	}
	// If another candidate wins or timeout elapses while this one is blocked
	// opening the stream, close the dialed conn immediately so race draining
	// does not wait out prefaceTimeout. Bind qc into a local so the closure
	// closes this conn deterministically instead of reading qconn, which
	// openDirectRung3 below reassigns.
	qc := qconn
	stopCancel := context.AfterFunc(dctx, func() { _ = qc.CloseWithError(0, "") })
	// Rung 3: the TLS handshake carried the token and flags, so the node
	// already routed the stream to its handler; open it with no preface. A
	// rejected 0-RTT attempt falls back to the 1-RTT connection.
	var pipe *quicPipe
	qconn, pipe, err = openDirectRung3(dctx, qconn, tg.Allow0RTT && tlsx.ClientSessionCache != nil)
	if err != nil {
		stopCancel()
		_ = qconn.CloseWithError(0, "")
		if qc != qconn {
			_ = qc.CloseWithError(0, "")
		}
		if unbind != nil {
			unbind()
		}
		phase := phaseConnect
		if tg.relay {
			phase = phasePair
		}
		return nil, wrapDialError(ctx, dctx, phase, tg.relay, errDetail, err)
	}
	if !tg.relay || tg.guard == nil {
		pipe.onClose = unbind
	}
	stopCancel()
	conn, err := p.verifyProbePipe(ctx, dctx, pipe, tg.relay, errDetail, verify)
	if err != nil {
		return nil, err
	}
	if tg.relay && tg.guard != nil {
		pipe.onClose = tg.guard.acquireOwner()
	}
	return conn, nil
}

func (p *Prober) verifyProbePipe(ctx, dctx context.Context, pipe *quicPipe, relay bool, errDetail string, verify func(ProbeConn) error) (ProbeConn, error) {
	// Bound the warmup verify by dctx (not only the parent ctx): DialEarly
	// (Allow0RTT) returns before any packet arrives from the peer, so a
	// blackholed 0-RTT candidate would otherwise hang for the full
	// prefaceTimeout (5s) instead of honoring Timeout (e.g. WarmLANTimeout).
	dialDeadline := time.Now().Add(prefaceTimeout)
	if dl, ok := dctx.Deadline(); ok && dl.Before(dialDeadline) {
		dialDeadline = dl
	}
	// pipe is never reassigned after openDirectRung3, so capturing it here is race-free.
	stopPipe := context.AfterFunc(dctx, func() { _ = pipe.Close() })
	if verify != nil {
		_ = pipe.SetDeadline(dialDeadline)
		if err := verify(pipe); err != nil {
			hsDone := pipe.handshakeComplete()
			stopPipe()
			_ = pipe.Close()
			phase := phaseDiag
			if !hsDone {
				if relay {
					phase = phasePair
				} else {
					phase = phaseConnect
				}
			}
			return nil, wrapDialError(ctx, dctx, phase, relay, errDetail, err)
		}
		_ = pipe.SetDeadline(time.Time{})
	}
	if !stopPipe() {
		_ = pipe.Close()
		return nil, wrapDialError(ctx, dctx, phaseDiag, relay, errDetail, dctx.Err())
	}
	return pipe, nil
}

// dialPhase orders how far a candidate dial progressed before failing, so
// candidate races surface the deepest stall rather than an arbitrary loser's
// abort (such as an unreachable LAN host candidate timing out after a WAN
// candidate already connected and failed in pairing or diagnostics).
type dialPhase int

const (
	phaseCanceled dialPhase = iota
	phaseConnect            // QUIC + TLS handshake to the peer or relay R
	phasePair               // peer-relay leg-open + DirectAck (waiting for R to pair A and B)
	phaseDiag               // warmup diag probe to the target B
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
	if ctx.Err() != nil {
		return &dialPhaseError{phase: phaseCanceled, relay: relay, detail: detail, err: ctx.Err()}
	}
	if errors.Is(err, context.Canceled) {
		return &dialPhaseError{phase: phaseCanceled, relay: relay, detail: detail, err: err}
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

// BetterProbeError picks the more informative failure between two losing
// candidates: the deeper phase reached always wins (diag > pairing > connect >
// canceled), and within the same phase a peer refusal/error beats a timeout.
func BetterProbeError(best, next error) error {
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
