package dial

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/cand"
	"tunn.sh/internal/x/link/internal/geneve"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/stun"
)

var (
	errUDPShutdown = errors.New("dial: UDP transport shut down")
	errStunResolve = errors.New("dial: STUN resolve failed")
)

// udpBundle holds one bound UDP socket together with its direct quic.Transport,
// virtual Geneve PacketConn + relay quic.Transport + Binder, STUN ChanConn
// view, and non-QUIC reader cancellation state.
//
// Ownership is transferred directly to the live connection (*quicPipe or
// *ExitConn). A bundle starts with refs == 1; retain increments refs for
// temporary sharing (e.g. Relay-First peer-relay + carryover directTrack) and
// close decrements refs, tearing down transports and socket once the last owner
// closes.
type udpBundle struct {
	pc           net.PacketConn
	tr           *quic.Transport
	relayMu      sync.Mutex
	relayClosed  bool
	relayTr      *quic.Transport
	genevePC     *geneve.PacketConn
	geneveBinder *geneve.Binder
	stunCh       chan stun.Datagram
	stunPC       *stun.ChanConn
	closed       chan struct{}
	ctx          context.Context
	cancel       context.CancelFunc
	refs         atomic.Int32
	closeOnce    sync.Once
}

// newTransportBundle wraps a migrated/probed (tr, pc) pair as a minimal
// *udpBundle owned by a live *quicPipe or *ExitConn.
func newTransportBundle(tr *quic.Transport, pc net.PacketConn) *udpBundle {
	if tr == nil && pc == nil {
		return nil
	}
	b := &udpBundle{tr: tr, pc: pc}
	b.refs.Store(1)
	return b
}

// wireUDP wraps a raw UDP PacketConn (and optional pre-created quic.Transport;
// when tr is nil it creates &quic.Transport{Conn: pc}) with its STUN ChanConn
// view, virtual Geneve relay transport + binder, and reader context.
//
// The raw UDP socket goes straight to quic.Transport — never wrapped — so
// quic-go keeps its native UDP fast path (GSO/GRO on non-Android Linux,
// recvmmsg/IP_PKTINFO/ECN/DPLPMTUD; Android disables only UDP_SEGMENT GSO
// via gso_android.go) and owns
// every read, decoding QUIC packets natively and handing non-QUIC packets back
// through ReadNonQUICPacket. On close, close the transports first (unblocking
// readers) and then the socket.
func wireUDP(ctx context.Context, pc net.PacketConn, tr *quic.Transport) *udpBundle {
	if tr == nil {
		tr = &quic.Transport{Conn: pc}
	}
	closed := make(chan struct{})
	stunCh := make(chan stun.Datagram, 32)
	stunPC := stun.NewChanConn(tr.WriteTo, tr.Conn.LocalAddr, stunCh, closed)
	genevePC := geneve.NewPacketConn(tr.WriteTo, tr.Conn.LocalAddr, closed)
	geneveBinder := geneve.NewBinder(tr.WriteTo, closed)
	udpCtx, udpCancel := context.WithCancel(ctx)
	b := &udpBundle{
		pc:           pc,
		tr:           tr,
		genevePC:     genevePC,
		geneveBinder: geneveBinder,
		stunCh:       stunCh,
		stunPC:       stunPC,
		closed:       closed,
		ctx:          udpCtx,
		cancel:       udpCancel,
	}
	b.refs.Store(1)
	return b
}

func (b *udpBundle) retain() *udpBundle {
	if b == nil {
		return nil
	}
	b.refs.Add(1)
	return b
}

func (b *udpBundle) close() {
	if b == nil {
		return
	}
	if b.refs.Add(-1) > 0 {
		return
	}
	b.closeOnce.Do(func() {
		if b.cancel != nil {
			b.cancel()
		}
		if b.closed != nil {
			close(b.closed)
		}
		b.relayMu.Lock()
		b.relayClosed = true
		relayTr := b.relayTr
		b.relayTr = nil
		b.relayMu.Unlock()
		if relayTr != nil {
			_ = relayTr.Close()
		}
		if b.genevePC != nil {
			_ = b.genevePC.Close()
		}
		if b.tr != nil {
			_ = b.tr.Close()
		}
		if b.pc != nil {
			_ = b.pc.Close()
		}
	})
}

// udpTransport owns a runner's or pinger's active UDP bundle during discovery
// and racing, before ownership is detached onto a winning connection (*quicPipe
// or *ExitConn). It is embedded by value in both pinger (`tunn ping`) and
// runner (`tunn dial`) so both share one UDP/STUN/QUIC/punch-probe
// implementation.
type udpTransport struct {
	udpMu       sync.RWMutex
	udpShutdown bool
	udpDead     atomic.Bool
	bundle      *udpBundle
	// srflxAlt holds a symmetric caller's secondary dual-STUN mapping
	// (link.CandidateSRFLXAlt) for the current UDP socket so callerCandidates
	// can advertise the (srflx, srflx-alt) stride pair to the node.
	srflxAlt *link.Candidate

	// Socket binder and test seams copied from the owner's config at construction.
	newSocket       func() (net.PacketConn, error)
	listenUDP       func(network, addr string) (net.PacketConn, error)
	socketControl   func(network, address string, c syscall.RawConn) error
	hasPublicV6     func() bool
	hasLocalV6      func() bool
	forbidLocalAddr string
}

// tuneUDPSocketBuffers raises SO_RCVBUF / SO_SNDBUF with a step-down ladder so
// Darwin/iOS sockets (where quic-go's single 7 MiB setsockopt fails with ENOBUFS
// against kern.ipc.maxsockbuf and leaves SO_SNDBUF at 9 KiB and SO_RCVBUF at
// ~196 KiB) still get multi-megabyte buffers. On Linux where 7 MiB is allowed,
// quic-go's subsequent SetReadBuffer/SetWriteBuffer raises them further.
func tuneUDPSocketBuffers(pc net.PacketConn) {
	if pc == nil {
		return
	}
	sizes := [...]int{4 << 20, 2 << 20, 1 << 20, 512 << 10}
	if rc, ok := pc.(interface{ SetReadBuffer(int) error }); ok {
		for _, sz := range sizes {
			if rc.SetReadBuffer(sz) == nil {
				break
			}
		}
	}
	if wc, ok := pc.(interface{ SetWriteBuffer(int) error }); ok {
		for _, sz := range sizes {
			if wc.SetWriteBuffer(sz) == nil {
				break
			}
		}
	}
}

func listenUDPWithControl(network, addr string, control func(network, address string, c syscall.RawConn) error) (net.PacketConn, error) {
	var (
		pc  net.PacketConn
		err error
	)
	if control == nil {
		pc, err = net.ListenPacket(network, addr)
	} else {
		lc := net.ListenConfig{Control: control}
		pc, err = lc.ListenPacket(context.Background(), network, addr)
	}
	if err == nil {
		tuneUDPSocketBuffers(pc)
	}
	return pc, err
}

// bind returns the caller's local UDP socket: the shared transport for STUN,
// punch probes and QUIC, so LAN and WAN see the same NAT mapping.
func (u *udpTransport) bind() (net.PacketConn, error) {
	if u.newSocket != nil {
		return u.newSocket()
	}
	if u.listenUDP != nil {
		return u.listenUDP("udp", ":0")
	}
	return listenUDPWithControl("udp", ":0", u.socketControl)
}

func (u *udpTransport) installLocked(b *udpBundle) {
	u.bundle = b
	u.srflxAlt = nil
	u.udpDead.Store(false)
}

func (u *udpTransport) currentBundle() *udpBundle {
	u.udpMu.RLock()
	b := u.bundle
	u.udpMu.RUnlock()
	return b
}

// detachBundle atomically removes and returns the active UDP bundle from u so
// ownership can be transferred directly to a winning connection. Returns nil if
// no bundle is currently installed.
func (u *udpTransport) detachBundle() *udpBundle {
	u.udpMu.Lock()
	b := u.bundle
	u.bundle = nil
	u.srflxAlt = nil
	u.udpDead.Store(false)
	u.udpMu.Unlock()
	return b
}

// detachBundleIf atomically removes and returns the active UDP bundle only if
// it is still want. Used by Relay-First carryover teardown so it never detaches
// a newer bundle installed by a subsequent redial.
func (u *udpTransport) detachBundleIf(want *udpBundle) *udpBundle {
	if want == nil {
		return nil
	}
	u.udpMu.Lock()
	if u.bundle != want {
		u.udpMu.Unlock()
		return nil
	}
	u.bundle = nil
	u.srflxAlt = nil
	u.udpDead.Store(false)
	u.udpMu.Unlock()
	return want
}

// initUDP binds a local UDP socket, installs quic.Transport + STUN channel
// views, and starts readNonQUIC on a child context. Returns errUDPShutdown if
// shutdownUDP has already run, ensuring no socket leaks after the owner exits.
func (u *udpTransport) initUDP(ctx context.Context, waiter *punchWaiter) error {
	u.udpMu.RLock()
	shut := u.udpShutdown
	u.udpMu.RUnlock()
	if shut {
		return errUDPShutdown
	}
	pc, err := u.bind()
	if err != nil {
		return err
	}
	if u.forbidLocalAddr != "" && pc.LocalAddr() != nil && pc.LocalAddr().String() == u.forbidLocalAddr {
		// Deliberately do not close pc: a real OS ephemeral bind cannot collide
		// with an already-open socket, so a match means a test seam returned the
		// active connection's own socket (see prepareQUICPath).
		return errSameLocalAddr
	}
	b := wireUDP(ctx, pc, nil)

	// Arm quic.Transport's non-QUIC packet queue synchronously before
	// publishing the bundle and returning. quic-go's handleNonQUICPacket drops
	// non-QUIC datagrams arriving before the first ReadNonQUICPacket call
	// allocates nonQUICPackets and sets readingNonQUICPackets=true, so
	// starting readNonQUIC asynchronously races with immediate STUN replies,
	// Geneve bind responses, and reverse PunchPing probes.
	armCtx, armCancel := context.WithCancel(context.Background())
	armCancel()
	_, _, _ = b.tr.ReadNonQUICPacket(armCtx, nil)

	u.udpMu.Lock()
	if u.udpShutdown {
		u.udpMu.Unlock()
		b.close()
		return errUDPShutdown
	}
	prev := u.bundle
	u.installLocked(b)
	u.udpMu.Unlock()
	prev.close()

	go u.readNonQUIC(b.ctx, b.tr, b.stunCh, b.genevePC, b.geneveBinder, waiter)
	return nil
}

// closeUDP tears down the current UDP bundle (if any).
// Safe to call repeatedly or when no socket is bound.
func (u *udpTransport) closeUDP() {
	u.teardownUDP(false)
}

// shutdownUDP permanently marks the UDP transport shut down and tears down any
// active bundle immediately.
func (u *udpTransport) shutdownUDP() {
	u.teardownUDP(true)
}

func (u *udpTransport) teardownUDP(markShutdown bool) {
	u.udpMu.Lock()
	if markShutdown {
		u.udpShutdown = true
	}
	b := u.bundle
	u.bundle = nil
	u.srflxAlt = nil
	u.udpDead.Store(false)
	u.udpMu.Unlock()

	b.close()
}

func (u *udpTransport) packetConn() net.PacketConn {
	if b := u.currentBundle(); b != nil {
		return b.pc
	}
	return nil
}

func (u *udpTransport) quicTransport() *quic.Transport {
	if b := u.currentBundle(); b != nil {
		return b.tr
	}
	return nil
}

func (b *udpBundle) getRelayTransport() *quic.Transport {
	if b == nil || b.genevePC == nil {
		return nil
	}
	b.relayMu.Lock()
	defer b.relayMu.Unlock()
	if b.relayClosed {
		return nil
	}
	if b.relayTr == nil {
		b.relayTr = &quic.Transport{Conn: b.genevePC}
	}
	return b.relayTr
}

func (u *udpTransport) relayQUICTransport() *quic.Transport {
	if b := u.currentBundle(); b != nil {
		return b.getRelayTransport()
	}
	return nil
}

func (u *udpTransport) geneveBindClient() *geneve.Binder {
	if b := u.currentBundle(); b != nil {
		return b.geneveBinder
	}
	return nil
}

// transportDead reports whether the active QUIC UDP transport is absent or
// has asynchronously closed (e.g. OS socket invalidation / ENOTCONN).
func (u *udpTransport) transportDead() bool {
	return u.udpDead.Load() || u.quicTransport() == nil
}

func (u *udpTransport) stunChanConn() *stun.ChanConn {
	if b := u.currentBundle(); b != nil {
		return b.stunPC
	}
	return nil
}

func (u *udpTransport) udpContext() context.Context {
	if b := u.currentBundle(); b != nil {
		return b.ctx
	}
	return nil
}

func (u *udpTransport) setSrflxAlt(c *link.Candidate) {
	u.udpMu.Lock()
	u.srflxAlt = c
	u.udpMu.Unlock()
}

func (u *udpTransport) getSrflxAlt() *link.Candidate {
	u.udpMu.RLock()
	c := u.srflxAlt
	u.udpMu.RUnlock()
	return c
}

// readNonQUIC drains the datagrams quic.Transport classifies as non-QUIC (both
// leading bits of the first byte clear), forwarding STUN replies to the STUN
// client view. A punch probe is the node's direct-path proof: it wakes the
// watcher registered for that token (so a route can dial without waiting for
// the relay's PunchResp) and, for a Ping, answers with a Pong so the node stops
// spraying early. An unregistered token is ignored — a probe the caller never
// asked for must not draw a reply.
func (u *udpTransport) readNonQUIC(ctx context.Context, tr *quic.Transport, stunCh chan stun.Datagram, genevePC *geneve.PacketConn, geneveBinder *geneve.Binder, waiter *punchWaiter) {
	if tr == nil {
		return
	}
	buf := make([]byte, 65535)
	for {
		n, addr, err := tr.ReadNonQUICPacket(ctx, buf)
		if err != nil {
			if ctx.Err() == nil {
				u.udpMu.RLock()
				if u.bundle != nil && u.bundle.tr == tr {
					u.udpDead.Store(true)
				}
				u.udpMu.RUnlock()
			}
			return
		}
		b := buf[:n]
		if et, vni, ok := link.ParseGeneveHeader(b); ok {
			switch et {
			case link.GeneveProtoControl:
				if geneveBinder != nil {
					geneveBinder.HandleControl(vni, addr, b[link.GeneveHeaderLen:])
				}
			case link.GeneveProtoQUIC:
				if genevePC != nil {
					if ap, ok := geneve.UDPAddrPort(addr); ok {
						genevePC.Deliver(vni, ap, b[link.GeneveHeaderLen:])
					}
				}
			}
			continue
		}
		if link.IsPunchProbe(b) {
			tok := link.PunchToken(b)
			if tok == "" || waiter == nil || !waiter.signalPunch(tok, addr) {
				continue
			}
			if link.PunchKind(b) == link.PunchKindPing {
				_, _ = tr.WriteTo(link.EncodePunchProbe(link.PunchKindPong, tok), addr)
			}
			continue
		}
		if !stun.IsPacket(b) {
			continue
		}
		cb := make([]byte, n)
		copy(cb, b)
		select {
		case stunCh <- stun.Datagram{Data: cb, Addr: addr}:
		default:
		}
	}
}

// hasRoutedPublicIPv6 reports whether the host has a public IPv6 address on its
// default-route interface, i.e. a global destination over IPv6 has a route.
func (u *udpTransport) hasRoutedPublicIPv6() bool {
	if u.hasPublicV6 != nil {
		return u.hasPublicV6()
	}
	return netiface.HasRoutedPublicIPv6(netiface.List())
}

// hasLocalIPv6 reports whether the local host has any non-loopback IPv6
// interface address (ULA or global unicast) capable of routing private/ULA
// IPv6 candidates.
func (u *udpTransport) hasLocalIPv6() bool {
	if u.hasLocalV6 != nil {
		return u.hasLocalV6()
	}
	if u.hasPublicV6 != nil && u.hasPublicV6() {
		return true
	}
	for _, a := range netiface.List() {
		if a.IP.Unmap().Is6() {
			return true
		}
	}
	return false
}

// canRouteCandidate reports whether the local host can plausibly route c.
// IPv4, non-IP hosts, and loopback IPv6 (::1) are always allowed. Global
// unicast IPv6 requires hasRoutedPublicIPv6(); ULA (fc00::/7) requires a
// matching local subnet via netiface.SameSubnet (or the hasLocalV6 test seam
// when set); other local/link-local IPv6 requires hasLocalIPv6().
func (u *udpTransport) canRouteCandidate(c link.Candidate) bool {
	ip, err := netip.ParseAddr(c.Host)
	if err != nil {
		return true
	}
	ip = ip.Unmap()
	if !ip.Is6() || ip.IsLoopback() {
		return true
	}
	if u.hasPublicV6 == nil && u.hasLocalV6 == nil {
		return netiface.CanRoute(netiface.List(), ip)
	}
	if netiface.IsPublic(ip) {
		return u.hasRoutedPublicIPv6()
	}
	if ip.IsPrivate() {
		if u.hasLocalV6 != nil {
			return u.hasLocalV6()
		}
		_, ok := netiface.SameSubnet(netiface.List(), ip)
		return ok
	}
	return u.hasLocalIPv6()
}

// filterRoutableCandidates drops candidates the local host cannot route (e.g.
// IPv6 candidates on an IPv4-only host) while preserving input order.
func (u *udpTransport) filterRoutableCandidates(cands []link.Candidate) []link.Candidate {
	if u.hasPublicV6 == nil && u.hasLocalV6 == nil {
		return cand.FilterRoutableLocal(cands)
	}
	return cand.FilterRoutable(cands, u.canRouteCandidate)
}

func disabledStun(s string) bool { return s == "" || s == "off" }

// detectSTUNDualWithV6 resolves primary/secondaries (plus optional IPv6 when
// wantV6 is true) and runs a bounded dual-stack STUN probe on the transport's
// STUN ChanConn. It returns the raw DualNATResult along with the derived IPv4
// and IPv6 srflx candidates, and retains any symmetric secondary mapping on u
// so callerCandidates can advertise the stride pair.
func (u *udpTransport) detectSTUNDualWithV6(ctx context.Context, primary string, secondaries []string, wantV6 bool, timeout, v6Grace time.Duration) (stun.DualNATResult, *link.Candidate, *link.Candidate, error) {
	u.setSrflxAlt(nil)
	stunPC := u.stunChanConn()
	if stunPC == nil {
		return stun.DualNATResult{}, nil, nil, errors.New("no STUN transport")
	}
	sctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dual, err := stun.GatherDual(sctx, stunPC, primary, secondaries, wantV6, v6Grace)
	if err != nil {
		if errors.Is(err, stun.ErrResolve) {
			return stun.DualNATResult{}, nil, nil, fmt.Errorf("%w: %w", errStunResolve, err)
		}
		return stun.DualNATResult{}, nil, nil, err
	}
	u.setSrflxAlt(natAltCandidate(dual.V4))
	return dual, natCandidate(dual.V4), v6Candidate(dual.V6), nil
}

// detectSTUNV6 runs an IPv6-only STUN probe (used on warm natcache hits where
// IPv4 STUN is skipped). Returns nil when IPv6 is unavailable, resolution
// fails, or the probe times out.
func (u *udpTransport) detectSTUNV6(ctx context.Context, primary string, secondaries []string, timeout time.Duration) *link.Candidate {
	stunPC := u.stunChanConn()
	if !u.hasRoutedPublicIPv6() || stunPC == nil {
		return nil
	}
	sctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	v6addr := stun.ResolveV6(sctx, primary, secondaries)
	if v6addr == nil {
		return nil
	}
	res, err := stun.DetectNATDual(sctx, stunPC, nil, v6addr, 0)
	if err != nil {
		return nil
	}
	return v6Candidate(res.V6)
}

// v6Candidate turns an IPv6 STUN mapping into a caller srflx candidate, or nil
// when the mapping is invalid or not a globally routable IPv6 address.
func v6Candidate(mapped netip.AddrPort) *link.Candidate {
	if !mapped.IsValid() || !mapped.Addr().Unmap().Is6() {
		return nil
	}
	return cand.SRFLXCandidate(mapped)
}

// natCandidate turns a NAT verdict into the srflx candidate the caller offers
// the node, or nil when no usable mapping was learned (no effective mapping,
// or a symmetric NAT without a second same-host mapping to form a port-stride
// pair).
//
// Unlike listener's srflxCandidate (which publishes long-lived room-wide WAN
// candidates via cand.SRFLXCandidate) and v6Candidate (IPv6 has no NAT, so
// ULA/link-local are already host candidates), natCandidate intentionally
// retains valid non-public IPv4 mappings (RFC 1918, CGNAT 100.64/10, loopback):
// a caller's srflx is ephemeral to one punch exchange, may be routable inside a
// shared CGNAT or enterprise STUN boundary (listener's punch handler accepts
// it), is needed for natCache hairpin comparison, and is exercised by loopback
// STUN harnesses.
func natCandidate(res stun.NATResult) *link.Candidate {
	mapped := res.EffectiveMapped()
	if !mapped.IsValid() || mapped.Port() == 0 {
		return nil
	}
	if res.Class == stun.NATSymmetric && !symmetricStridePair(res) {
		return nil
	}
	return &link.Candidate{Type: "srflx", Host: mapped.Addr().Unmap().String(), Port: int(mapped.Port())}
}

// natAltCandidate returns the secondary dual-STUN mapping for a symmetric NAT
// when both mappings share the same IP and differ in port, so the node can
// predict the caller's next NAT port allocation. Returns nil for cone,
// split-exit, or single-mapping results. Uses the same IPv4 address policy as
// natCandidate so symmetric stride pairs stay consistent.
func natAltCandidate(res stun.NATResult) *link.Candidate {
	if res.Class != stun.NATSymmetric || !symmetricStridePair(res) {
		return nil
	}
	return &link.Candidate{
		Type: link.CandidateSRFLXAlt,
		Host: res.Mapped2.Addr().Unmap().String(),
		Port: int(res.Mapped2.Port()),
	}
}

// symmetricStridePair reports whether res carries two valid mappings on the
// same IP with distinct ports, which is required to estimate a port stride.
func symmetricStridePair(res stun.NATResult) bool {
	if !res.Mapped.IsValid() || !res.Mapped2.IsValid() {
		return false
	}
	if res.Mapped.Port() == 0 || res.Mapped2.Port() == 0 {
		return false
	}
	return res.Mapped.Addr().Unmap() == res.Mapped2.Addr().Unmap() && res.Mapped.Port() != res.Mapped2.Port()
}

// callerCandidates is the set of candidates the caller offers the node and
// relay so they can spray probes back: the caller's srflx mappings (IPv4, any
// symmetric srflx-alt companion, and IPv6, when known) and its host addresses,
// all on the shared socket's port, deduplicated by (Host, Port) with srflx
// preferred over host.
func (u *udpTransport) callerCandidates(srflx, srflx6 *link.Candidate) []link.Candidate {
	port := 0
	if pc := u.packetConn(); pc != nil {
		if ua, ok := pc.LocalAddr().(*net.UDPAddr); ok {
			port = ua.Port
		}
	}
	var out []link.Candidate
	if srflx != nil {
		out = append(out, *srflx)
		if alt := u.getSrflxAlt(); alt != nil && alt.Host == srflx.Host && alt.Port != srflx.Port {
			out = append(out, *alt)
		}
	}
	if srflx6 != nil {
		out = append(out, *srflx6)
	}
	for _, a := range netiface.List() {
		out = append(out, link.Candidate{Type: "host", Host: a.IP.String(), Port: port})
	}
	return dedupeCandidates(out)
}

// dialQUIC opens one QUIC connection to a candidate over the active
// quic.Transport. When allow0RTT is true AND tlsx carries a client session
// cache it uses DialEarly so a cached ticket resumes in 0-RTT; unverified
// candidates pass allow0RTT=false so an unreachable IP cannot falsely "connect"
// before any server packet arrives. Plain Dial still mints and saves the
// session ticket via ClientSessionCache when the handshake succeeds.
func (u *udpTransport) dialQUIC(ctx context.Context, addr net.Addr, tlsx *tls.Config, qc *quic.Config, allow0RTT bool) (*quic.Conn, error) {
	tr := u.quicTransport()
	if tr == nil {
		return nil, errors.New("no transport")
	}
	if allow0RTT && tlsx.ClientSessionCache != nil {
		return tr.DialEarly(ctx, addr, tlsx, qc)
	}
	return tr.Dial(ctx, addr, tlsx, qc)
}

// bindGeneve completes the caller's 3-way anti-amplification Geneve Bind
// against relayAddr for (vni, token), returning as soon as BindAnswer is sent
// so the caller can pipeline its QUIC ClientHello immediately behind it.
func (u *udpTransport) bindGeneve(ctx context.Context, relayAddr *net.UDPAddr, vni uint32, token string) (func(), error) {
	b := u.geneveBindClient()
	if b == nil {
		return nil, errors.New("no geneve binder")
	}
	return b.BindCancel(ctx, relayAddr, vni, token, false)
}

// unbindGeneve sends a best-effort GeneveUnbind control datagram to relayAddr
// so the relay immediately releases its VNI forwarding slot.
func (u *udpTransport) unbindGeneve(relayAddr *net.UDPAddr, vni uint32, token string) {
	if b := u.geneveBindClient(); b != nil {
		b.Unbind(relayAddr, vni, token)
	}
}

// dialRelayQUIC opens one end-to-end QUIC connection to target B over the
// virtual Geneve PacketConn (relayTr), addressing R on the negotiated VNI.
func (u *udpTransport) dialRelayQUIC(ctx context.Context, addr geneve.Addr, tlsx *tls.Config, qc *quic.Config, allow0RTT bool) (*quic.Conn, error) {
	tr := u.relayQUICTransport()
	if tr == nil {
		return nil, errors.New("no relay transport")
	}
	if allow0RTT && tlsx.ClientSessionCache != nil {
		return tr.DialEarly(ctx, addr, tlsx, qc)
	}
	return tr.Dial(ctx, addr, tlsx, qc)
}

// spray sends punch probes at cands for dur, so the caller's own NAT pinhole
// opens while the peer does the same. Used for WAN candidates and in-room peer
// relays.
func (u *udpTransport) spray(ctx context.Context, cands []link.Candidate, token string, dur time.Duration) {
	cands = u.filterRoutableCandidates(cands)
	tr := u.quicTransport()
	if u.packetConn() == nil || tr == nil || len(cands) == 0 {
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
	pkt := link.EncodePunchProbe(link.PunchKindPing, token)
	go func() {
		fire := func() {
			for _, a := range addrs {
				_, _ = tr.WriteTo(pkt, a)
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
