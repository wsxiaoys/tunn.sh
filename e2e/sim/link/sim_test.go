package linksim

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/linktest"
	"tunn.sh/internal/x/link/listener"
	"tunn.sh/internal/x/testing/natlab"
)

// ── Controllable In-Process Central Relay ───────────────────────────────────

// relayDirPipe models one half-duplex direction of a central relay connection
// with controllable latency, silent blackhole, read deadlines, and instant RST.
type relayDirPipe struct {
	mu               sync.Mutex
	buf              bytes.Buffer
	eof              bool
	writeClosed      bool
	closed           bool
	readDDL          time.Time
	notify           chan struct{}
	relay            *simCentralRelay
	inCh             chan relayChunk
	doneCh           chan struct{}
	stopOnce         sync.Once
	latchedBlackhole atomic.Bool
}

type relayChunk struct {
	data      []byte
	deliverAt time.Time
	eof       bool
}

func newRelayDirPipe(relay *simCentralRelay) *relayDirPipe {
	p := &relayDirPipe{
		notify: make(chan struct{}, 1),
		relay:  relay,
		inCh:   make(chan relayChunk, 512),
		doneCh: make(chan struct{}),
	}
	go p.pump()
	return p
}

func (p *relayDirPipe) wake() {
	select {
	case p.notify <- struct{}{}:
	default:
	}
}

func (p *relayDirPipe) pump() {
	for {
		select {
		case <-p.doneCh:
			return
		case ch := <-p.inCh:
			if wait := time.Until(ch.deliverAt); wait > 0 {
				t := time.NewTimer(wait)
				select {
				case <-t.C:
				case <-p.doneCh:
					t.Stop()
					return
				}
			}
			// Re-check blackhole at delivery time so in-flight chunks are also
			// dropped when a blackhole activates mid-flight. Once a byte is
			// dropped on a TCP pipe, latch the blackhole permanently on this
			// pipe so it never resumes delivering gapped bytes on the same
			// stream (which violates TCP in-order byte-stream semantics).
			if p.latchedBlackhole.Load() || p.relay.dataBlackhole.Load() {
				p.latchedBlackhole.Store(true)
				if ch.eof {
					return
				}
				continue
			}
			p.mu.Lock()
			if !p.closed {
				if len(ch.data) > 0 {
					p.buf.Write(ch.data)
				}
				if ch.eof {
					p.eof = true
				}
				p.wake()
			}
			p.mu.Unlock()
			if ch.eof {
				return
			}
		}
	}
}

func (p *relayDirPipe) Write(b []byte) (int, error) {
	p.mu.Lock()
	closed := p.closed || p.writeClosed || p.eof
	p.mu.Unlock()
	if closed {
		return 0, net.ErrClosed
	}
	if p.latchedBlackhole.Load() || p.relay.dataBlackhole.Load() {
		// Silently drop data like a blackholed TCP connection and latch this
		// pipe dead so later writes never create a byte-stream hole.
		p.latchedBlackhole.Store(true)
		return len(b), nil
	}
	lat := time.Duration(p.relay.dataLatencyNs.Load())
	cp := append([]byte(nil), b...)
	select {
	case p.inCh <- relayChunk{data: cp, deliverAt: time.Now().Add(lat)}:
		return len(b), nil
	case <-p.doneCh:
		return 0, net.ErrClosed
	}
}

func (p *relayDirPipe) CloseWrite() error {
	p.mu.Lock()
	if p.closed || p.writeClosed {
		p.mu.Unlock()
		return nil
	}
	p.writeClosed = true
	p.mu.Unlock()
	if p.latchedBlackhole.Load() || p.relay.dataBlackhole.Load() {
		p.latchedBlackhole.Store(true)
	}
	lat := time.Duration(p.relay.dataLatencyNs.Load())
	select {
	case p.inCh <- relayChunk{eof: true, deliverAt: time.Now().Add(lat)}:
	case <-p.doneCh:
	}
	return nil
}

func (p *relayDirPipe) Read(b []byte) (int, error) {
	for {
		p.mu.Lock()
		if p.buf.Len() > 0 {
			n, err := p.buf.Read(b)
			p.mu.Unlock()
			return n, err
		}
		if p.closed {
			p.mu.Unlock()
			return 0, io.EOF
		}
		if p.eof {
			p.mu.Unlock()
			return 0, io.EOF
		}
		ddl := p.readDDL
		p.mu.Unlock()

		var (
			timer   *time.Timer
			timeout <-chan time.Time
		)
		if !ddl.IsZero() {
			d := time.Until(ddl)
			if d <= 0 {
				return 0, relayTimeoutErr{}
			}
			timer = time.NewTimer(d)
			timeout = timer.C
		}
		select {
		case <-p.notify:
			if timer != nil {
				timer.Stop()
			}
		case <-p.doneCh:
			if timer != nil {
				timer.Stop()
			}
			return 0, io.EOF
		case <-timeout:
			return 0, relayTimeoutErr{}
		}
	}
}

func (p *relayDirPipe) SetReadDeadline(t time.Time) error {
	p.mu.Lock()
	p.readDDL = t
	p.wake()
	p.mu.Unlock()
	return nil
}

func (p *relayDirPipe) Close() {
	p.stopOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		p.wake()
		p.mu.Unlock()
		close(p.doneCh)
	})
}

type relayTimeoutErr struct{}

func (relayTimeoutErr) Error() string   { return "relay i/o timeout" }
func (relayTimeoutErr) Timeout() bool   { return true }
func (relayTimeoutErr) Temporary() bool { return true }

type relayDummyAddr string

func (a relayDummyAddr) Network() string { return "sim-relay" }
func (a relayDummyAddr) String() string  { return string(a) }

// controllableRelayEnd is one end of a controllable full-duplex central relay
// pipe. It implements both net.Conn and link.Duplex.
type controllableRelayEnd struct {
	id      uint64
	r       *relayDirPipe
	w       *relayDirPipe
	local   relayDummyAddr
	remote  relayDummyAddr
	onClose func()
	once    sync.Once
}

func (c *controllableRelayEnd) Read(p []byte) (int, error)         { return c.r.Read(p) }
func (c *controllableRelayEnd) Write(p []byte) (int, error)        { return c.w.Write(p) }
func (c *controllableRelayEnd) CloseWrite() error                  { return c.w.CloseWrite() }
func (c *controllableRelayEnd) LocalAddr() net.Addr                { return c.local }
func (c *controllableRelayEnd) RemoteAddr() net.Addr               { return c.remote }
func (c *controllableRelayEnd) SetDeadline(t time.Time) error      { return c.r.SetReadDeadline(t) }
func (c *controllableRelayEnd) SetReadDeadline(t time.Time) error  { return c.r.SetReadDeadline(t) }
func (c *controllableRelayEnd) SetWriteDeadline(t time.Time) error { return nil }

func (c *controllableRelayEnd) Close() error {
	c.once.Do(func() {
		c.r.Close()
		_ = c.w.CloseWrite()
		if c.onClose != nil {
			c.onClose()
		}
	})
	return nil
}

// Reset immediately hard-closes both directions without flushing queued writes
// (modeling a TCP RST).
func (c *controllableRelayEnd) Reset() {
	c.r.Close()
	c.w.Close()
	c.once.Do(func() {
		if c.onClose != nil {
			c.onClose()
		}
	})
}

type simCentralRelay struct {
	sim *linkSim

	dataLatencyNs   atomic.Int64
	dataBlackhole   atomic.Bool
	signalBlackhole atomic.Bool
	resumeFallback  atomic.Bool
	totalDials      atomic.Int64
	poolRetires     atomic.Int64

	mu             sync.Mutex
	dialRelayErr   error
	dialRelayDelay time.Duration
	signalErr      error
	signalLatency  time.Duration
	nextConnID     uint64
	activeConns    map[uint64]*controllableRelayEnd
	serverConns    map[uint64]*controllableRelayEnd
}

func newSimCentralRelay(sim *linkSim, latency time.Duration) *simCentralRelay {
	r := &simCentralRelay{
		sim:         sim,
		activeConns: make(map[uint64]*controllableRelayEnd),
		serverConns: make(map[uint64]*controllableRelayEnd),
	}
	r.dataLatencyNs.Store(int64(latency))
	r.resumeFallback.Store(true)
	return r
}

func (r *simCentralRelay) SetLatency(d time.Duration) {
	r.dataLatencyNs.Store(int64(d))
}

func (r *simCentralRelay) SetDataBlackhole(on bool) {
	r.dataBlackhole.Store(on)
}

func (r *simCentralRelay) SetSignalBlackhole(on bool) {
	r.signalBlackhole.Store(on)
}

func (r *simCentralRelay) SetDialRelayError(err error) {
	r.mu.Lock()
	r.dialRelayErr = err
	r.mu.Unlock()
}

func (r *simCentralRelay) SetDialRelayDelay(d time.Duration) {
	r.mu.Lock()
	r.dialRelayDelay = d
	r.mu.Unlock()
}

func (r *simCentralRelay) SetSignalError(err error) {
	r.mu.Lock()
	r.signalErr = err
	r.mu.Unlock()
}

func (r *simCentralRelay) SetSignalLatency(d time.Duration) {
	r.mu.Lock()
	r.signalLatency = d
	r.mu.Unlock()
}

func (r *simCentralRelay) SetResumeFallback(v bool) {
	r.resumeFallback.Store(v)
}

func (r *simCentralRelay) RetireStalePool(time.Time) {
	r.poolRetires.Add(1)
}

func (r *simCentralRelay) ActiveConnCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.activeConns)
}

// DropActiveConns immediately RSTs/closes all currently open central-relay
// data-plane connections without preventing future dials.
func (r *simCentralRelay) DropActiveConns() int {
	r.mu.Lock()
	clientConns := make([]*controllableRelayEnd, 0, len(r.activeConns))
	for _, c := range r.activeConns {
		clientConns = append(clientConns, c)
	}
	serverConns := make([]*controllableRelayEnd, 0, len(r.serverConns))
	for _, c := range r.serverConns {
		serverConns = append(serverConns, c)
	}
	r.mu.Unlock()
	for _, c := range clientConns {
		c.Reset()
	}
	for _, c := range serverConns {
		c.Reset()
	}
	return len(clientConns)
}

func (r *simCentralRelay) waitSignal(ctx context.Context) error {
	if r.signalBlackhole.Load() {
		<-ctx.Done()
		return ctx.Err()
	}
	r.mu.Lock()
	lat := r.signalLatency
	err := r.signalErr
	r.mu.Unlock()
	if lat > 0 {
		t := time.NewTimer(lat)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
	}
	return err
}

func (r *simCentralRelay) StartPunch(ctx context.Context) (link.RelayPunch, error) {
	if err := r.waitSignal(ctx); err != nil {
		return nil, err
	}
	return &linktest.PunchFunc{
		ExchangeFn: func(req link.PunchReq) (link.PunchResp, error) {
			if err := r.waitSignal(ctx); err != nil {
				return link.PunchResp{}, err
			}
			return r.sim.handlePunch(ctx, req), nil
		},
	}, nil
}

func (r *simCentralRelay) DialRelay(ctx context.Context) (link.Duplex, error) {
	r.totalDials.Add(1)
	if r.dataBlackhole.Load() {
		// Still return a pipe when blackholed? No — if DialRelay itself is
		// blackholed, hang until ctx expires (like TCP SYN drop).
		<-ctx.Done()
		return nil, ctx.Err()
	}
	r.mu.Lock()
	delay := r.dialRelayDelay
	derr := r.dialRelayErr
	r.mu.Unlock()
	if delay > 0 {
		t := time.NewTimer(delay)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		}
	}
	if derr != nil {
		return nil, derr
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	c2s := newRelayDirPipe(r)
	s2c := newRelayDirPipe(r)

	r.mu.Lock()
	r.nextConnID++
	id := r.nextConnID
	clientEnd := &controllableRelayEnd{
		id:     id,
		r:      s2c,
		w:      c2s,
		local:  relayDummyAddr(fmt.Sprintf("client-relay-%d", id)),
		remote: relayDummyAddr("sim-central-relay"),
	}
	serverEnd := &controllableRelayEnd{
		id:     id,
		r:      c2s,
		w:      s2c,
		local:  relayDummyAddr("sim-central-relay"),
		remote: relayDummyAddr(fmt.Sprintf("client-relay-%d", id)),
	}
	clientEnd.onClose = func() {
		r.mu.Lock()
		delete(r.activeConns, id)
		r.mu.Unlock()
	}
	serverEnd.onClose = func() {
		r.mu.Lock()
		delete(r.serverConns, id)
		r.mu.Unlock()
	}
	r.activeConns[id] = clientEnd
	r.serverConns[id] = serverEnd
	r.mu.Unlock()

	if r.resumeFallback.Load() {
		go r.sim.targetLn.ServeResume(serverEnd)
	} else {
		go func() {
			defer serverEnd.Close()
			_, _ = io.Copy(serverEnd, serverEnd)
		}()
	}
	return clientEnd, nil
}

func (r *simCentralRelay) Relay(ctx context.Context, req link.RelayReq) (link.RelayResp, error) {
	if err := r.waitSignal(ctx); err != nil {
		return link.RelayResp{}, err
	}
	return r.sim.handlePeerRelaySignal(ctx, req, nil)
}

func (r *simCentralRelay) RelayStream(ctx context.Context, req link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
	if err := r.waitSignal(ctx); err != nil {
		return link.RelayResp{}, err
	}
	return r.sim.handlePeerRelaySignal(ctx, req, onOffer)
}

// ── Peer-Relay Node ─────────────────────────────────────────────────────────

type simPeerRelay struct {
	name    string
	ep      *natlab.Endpoint
	ln      *listener.Listener
	enabled atomic.Bool
}

// ── Link Simulation Fixture ─────────────────────────────────────────────────

type simOptions struct {
	seed               int64
	callerNAT          natlab.NATKind
	targetNAT          natlab.NATKind
	directCandidates   bool
	numPeerRelays      int
	enableIPv6         bool
	v6StatefulFirewall bool
	splitTunnelSTUN    bool

	directLatency       time.Duration
	peerRelayLatency    time.Duration
	centralRelayLatency time.Duration

	// Optional dial.Config timing overrides (0 = fast simulation defaults).
	headStart             time.Duration
	wanWindow             time.Duration
	peerRelayWindow       time.Duration
	upgradeDelay          time.Duration
	upgradeWindow         time.Duration
	upgradeCooldown       time.Duration
	upgradeBackoff        []time.Duration
	degradeCheckInterval  time.Duration
	degradeConfirmDelay   time.Duration
	degradeBackoff        []time.Duration
	pingInterval          time.Duration
	activeMigrateTimeout  time.Duration
	activeMigrateCooldown time.Duration
	carryoverSwapDelay    time.Duration
	disableRelayFirst     bool
	disablePeerRelay      bool
	resumeGraceTTL        time.Duration
	onStream              func(context.Context, net.Conn)
}

func defaultSimOptions(seed int64) simOptions {
	return simOptions{
		seed:                  seed,
		callerNAT:             natlab.Cone,
		targetNAT:             natlab.Cone,
		directCandidates:      true,
		numPeerRelays:         2,
		directLatency:         10 * time.Millisecond, // ~20ms RTT
		peerRelayLatency:      20 * time.Millisecond, // ~60ms RTT (20+10 each way)
		centralRelayLatency:   40 * time.Millisecond, // ~80ms RTT
		headStart:             30 * time.Millisecond,
		wanWindow:             400 * time.Millisecond,
		peerRelayWindow:       800 * time.Millisecond,
		upgradeDelay:          250 * time.Millisecond,
		upgradeWindow:         1200 * time.Millisecond,
		upgradeCooldown:       400 * time.Millisecond,
		upgradeBackoff:        []time.Duration{250 * time.Millisecond, 500 * time.Millisecond},
		degradeCheckInterval:  100 * time.Millisecond,
		degradeConfirmDelay:   250 * time.Millisecond,
		degradeBackoff:        []time.Duration{400 * time.Millisecond, 800 * time.Millisecond},
		pingInterval:          500 * time.Millisecond,
		activeMigrateTimeout:  500 * time.Millisecond,
		activeMigrateCooldown: -1, // allow back-to-back roam tests
		carryoverSwapDelay:    -1,
	}
}

type relaySignalRecord struct {
	Exclude         []string
	EligibleEnabled []string
	NoEligibleRelay bool
}

type linkSim struct {
	t      *testing.T
	opts   simOptions
	ctx    context.Context
	cancel context.CancelFunc

	wan           *natlab.WAN
	stunPrimary   netip.AddrPort
	stunSecondary netip.AddrPort

	targetPriv    ed25519.PrivateKey
	targetPub     ed25519.PublicKey
	targetKeyLine string
	targetEP      *natlab.Endpoint
	targetLn      *listener.Listener

	peerRelays []*simPeerRelay
	relay      *simCentralRelay

	probeCh     chan struct{}
	netChangeCh chan link.NetChange

	nextVNI atomic.Uint32
	logBuf  syncBuffer

	mu                sync.Mutex
	callerNAT         natlab.NATKind
	targetNAT         natlab.NATKind
	callerV6Enabled   bool
	callerV4Blackhole bool
	callerV6Blackhole bool
	callerNAT64Prefix netip.Prefix
	callerNAT64Kind   natlab.NATKind
	clientEPs         []*natlab.Endpoint
	clientPeerImp     map[netip.AddrPort]natlab.Impairment
	peerToClientImp   map[*natlab.Endpoint]natlab.Impairment
	routes            []link.Route
	linkStates        []bool
	reconnects        []link.ReconnectStatus
	routeNotify       chan struct{}
	relaySignals      []relaySignalRecord
}

func newLinkSim(t *testing.T, opts simOptions) *linkSim {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())

	s := &linkSim{
		t:               t,
		opts:            opts,
		ctx:             ctx,
		cancel:          cancel,
		wan:             natlab.New(opts.seed),
		callerNAT:       opts.callerNAT,
		targetNAT:       opts.targetNAT,
		callerV6Enabled: opts.enableIPv6,
		probeCh:         make(chan struct{}, 16),
		netChangeCh:     make(chan link.NetChange, 16),
		clientPeerImp:   make(map[netip.AddrPort]natlab.Impairment),
		peerToClientImp: make(map[*natlab.Endpoint]natlab.Impairment),
		routeNotify:     make(chan struct{}, 64),
	}
	s.nextVNI.Store(0x2000)

	s.stunPrimary = s.wan.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 10}))
	s.stunSecondary = s.wan.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 11}))

	// Target listener with resume enabled and pure byte echo on OnStream.
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate target key: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("ssh pubkey: %v", err)
	}
	s.targetPriv = priv
	s.targetPub = pub
	s.targetKeyLine = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))

	s.targetEP = s.wan.Add("target", opts.targetNAT)
	s.targetEP.SetImpairment(natlab.Impairment{Latency: opts.directLatency})
	if opts.enableIPv6 {
		s.targetEP.EnableIPv6(opts.v6StatefulFirewall)
	}

	ln, err := listener.New(listener.Config{
		HostKey:        priv,
		StunPrimary:    "off",
		DisableMDNS:    true,
		DisableExit:    true,
		ResumeGraceTTL: opts.resumeGraceTTL,
		ListenUDP:      func(string, string) (net.PacketConn, error) { return s.targetEP, nil },
		OnStream: func(sctx context.Context, c net.Conn) {
			defer c.Close()
			s.targetLn.AttachResumeOwner(c, "sim-caller")
			if opts.onStream != nil {
				opts.onStream(sctx, c)
				return
			}
			_, _ = io.Copy(c, c)
		},
		Log: io.Discard,
	})
	if err != nil {
		t.Fatalf("listener.New(target): %v", err)
	}
	s.targetLn = ln
	go ln.Start(ctx)

	// Geneve peer-relay nodes.
	for i := 0; i < opts.numPeerRelays; i++ {
		pr := s.newPeerRelay(fmt.Sprintf("peer-relay-%d", i+1))
		s.peerRelays = append(s.peerRelays, pr)
	}

	// Central relay.
	s.relay = newSimCentralRelay(s, opts.centralRelayLatency)

	// Configure baseline direct & peer-relay link latencies.
	s.SetDirectImpairment(natlab.Impairment{Latency: opts.directLatency})
	for _, pr := range s.peerRelays {
		s.SetPeerRelayImpairment(pr, natlab.Impairment{Latency: opts.peerRelayLatency})
	}

	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("linksim logs:\n%s", s.logBuf.String())
		}
		cancel()
		_ = s.targetLn.Close()
		_ = s.targetEP.Close()
		for _, pr := range s.peerRelays {
			_ = pr.ln.Close()
			_ = pr.ep.Close()
		}
		s.relay.DropActiveConns()
		s.mu.Lock()
		eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
		s.mu.Unlock()
		for _, ep := range eps {
			_ = ep.Close()
		}
	})

	return s
}

func (s *linkSim) newPeerRelay(name string) *simPeerRelay {
	s.t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		s.t.Fatalf("generate peer-relay key %s: %v", name, err)
	}
	ep := s.wan.Add(name, natlab.Public)
	ep.SetImpairment(natlab.Impairment{Latency: 10 * time.Millisecond})
	ln, err := listener.New(listener.Config{
		HostKey:     priv,
		StunPrimary: "off",
		DisableMDNS: true,
		DisableExit: true,
		ListenUDP:   func(string, string) (net.PacketConn, error) { return ep, nil },
		Log:         io.Discard,
	})
	if err != nil {
		s.t.Fatalf("listener.New(%s): %v", name, err)
	}
	go ln.Start(s.ctx)
	pr := &simPeerRelay{name: name, ep: ep, ln: ln}
	pr.enabled.Store(true)
	return pr
}

func (s *linkSim) listenClientUDP(_, _ string) (net.PacketConn, error) {
	s.mu.Lock()
	id := len(s.clientEPs) + 1
	callerNAT := s.callerNAT
	v6Enabled := s.callerV6Enabled
	v4BH := s.callerV4Blackhole
	v6BH := s.callerV6Blackhole
	nat64Pfx := s.callerNAT64Prefix
	nat64Kind := s.callerNAT64Kind

	var ep *natlab.Endpoint
	name := fmt.Sprintf("client-%d", id)
	if s.opts.splitTunnelSTUN {
		ep = s.wan.AddSplit(name, callerNAT)
		ep.ProxyRoute(s.stunSecondary)
	} else {
		ep = s.wan.Add(name, callerNAT)
	}
	ep.SetImpairment(natlab.Impairment{Latency: s.opts.directLatency})
	if v6Enabled {
		ep.EnableIPv6(s.opts.v6StatefulFirewall)
	}
	if v4BH {
		ep.BlackholeIPv4(true)
	}
	if v6BH {
		ep.BlackholeIPv6(true)
	}
	if nat64Pfx.IsValid() {
		ep.EnableNAT64(nat64Pfx, nat64Kind)
	}
	for peer, imp := range s.clientPeerImp {
		ep.SetPeerImpairment(peer, imp)
	}
	clientAddr := ep.PublicAddr()
	clientV6 := ep.V6Addr()
	for peerEP, imp := range s.peerToClientImp {
		peerEP.SetPeerImpairment(clientAddr, imp)
		if clientV6.IsValid() {
			peerEP.SetPeerImpairment(clientV6, imp)
		}
	}
	s.clientEPs = append(s.clientEPs, ep)
	s.mu.Unlock()
	return ep, nil
}

func (s *linkSim) Dial(ctx context.Context) (net.Conn, error) {
	return dial.Dial(ctx, dial.Config{
		Relay:                 "sim-relay",
		Target:                "target.tunn",
		StunPrimary:           s.stunPrimary.String(),
		StunSecondary:         s.stunSecondary.String(),
		DisableMDNS:           true,
		DisableNATCache:       true,
		DisablePeerCache:      true,
		DisableRelayFirst:     s.opts.disableRelayFirst,
		DisablePeerRelay:      s.opts.disablePeerRelay,
		Debug:                 true,
		Log:                   &s.logBuf,
		HeadStart:             s.opts.headStart,
		WanWindow:             s.opts.wanWindow,
		PeerRelayWindow:       s.opts.peerRelayWindow,
		UpgradeDelay:          s.opts.upgradeDelay,
		UpgradeWindow:         s.opts.upgradeWindow,
		UpgradeCooldown:       s.opts.upgradeCooldown,
		UpgradeBackoff:        s.opts.upgradeBackoff,
		DegradeCheckInterval:  s.opts.degradeCheckInterval,
		DegradeConfirmDelay:   s.opts.degradeConfirmDelay,
		DegradeBackoff:        s.opts.degradeBackoff,
		PingInterval:          s.opts.pingInterval,
		ActiveMigrateTimeout:  s.opts.activeMigrateTimeout,
		ActiveMigrateCooldown: s.opts.activeMigrateCooldown,
		CarryoverSwapDelay:    s.opts.carryoverSwapDelay,
		ListenUDP:             s.listenClientUDP,
		RelayTransport:        s.relay,
		Probe:                 s.probeCh,
		Subscribe: func(subCtx context.Context) (<-chan link.NetChange, func()) {
			out := make(chan link.NetChange, 16)
			done := make(chan struct{})
			go func() {
				defer close(out)
				for {
					select {
					case <-subCtx.Done():
						return
					case <-done:
						return
					case ev := <-s.netChangeCh:
						select {
						case out <- ev:
						case <-subCtx.Done():
							return
						case <-done:
							return
						}
					}
				}
			}()
			var once sync.Once
			return out, func() { once.Do(func() { close(done) }) }
		},
		OnRoute: func(rt link.Route) {
			s.mu.Lock()
			s.routes = append(s.routes, rt)
			s.mu.Unlock()
			select {
			case s.routeNotify <- struct{}{}:
			default:
			}
		},
		OnLink: func(up bool) {
			s.mu.Lock()
			s.linkStates = append(s.linkStates, up)
			s.mu.Unlock()
		},
		OnReconnect: func(st link.ReconnectStatus) {
			s.mu.Lock()
			s.reconnects = append(s.reconnects, st)
			s.mu.Unlock()
		},
	})
}

func (s *linkSim) handlePunch(ctx context.Context, req link.PunchReq) link.PunchResp {
	resp := s.targetLn.HandlePunch(ctx, req)
	if !s.opts.directCandidates {
		resp.Candidates = nil
		return resp
	}
	var cands []link.Candidate
	if s.targetEP.Kind() != natlab.Symmetric {
		cands = append(cands, srflxCand(s.targetEP.PublicAddr()))
	}
	if v6 := s.targetEP.V6Addr(); v6.IsValid() {
		cands = append(cands, hostCand(v6))
	}
	resp.Candidates = cands
	return resp
}

func (s *linkSim) handlePeerRelaySignal(ctx context.Context, req link.RelayReq, onOffer func(link.RelayOffer) bool) (resp link.RelayResp, err error) {
	excluded := make(map[string]bool, len(req.Exclude))
	for _, raw := range req.Exclude {
		if n := strings.ToLower(strings.TrimSpace(raw)); n != "" {
			excluded[n] = true
		}
	}
	defer func() {
		var eligible []string
		for _, pr := range s.peerRelays {
			if pr.enabled.Load() && !excluded[strings.ToLower(pr.name)] {
				eligible = append(eligible, pr.name)
			}
		}
		s.recordRelaySignal(req.Exclude, eligible, !resp.OK && resp.Code == link.ErrCodeNoRelay)
	}()
	var (
		offers  []link.RelayOffer
		emitted int
	)
	targetCands := []link.Candidate{srflxCand(s.targetEP.PublicAddr())}
	for _, pr := range s.peerRelays {
		if !pr.enabled.Load() || excluded[strings.ToLower(pr.name)] {
			continue
		}
		vni := s.nextVNI.Add(1)
		tokA := randHex(16)
		tokB := randHex(16)
		punchTok := randHex(16)
		prCands := []link.Candidate{srflxCand(pr.ep.PublicAddr())}

		armResp, cleanup := pr.ln.HandleRelay(ctx, link.RelayControl{
			Role:                  "relay",
			VNI:                   vni,
			TokenA:                tokA,
			TokenB:                tokB,
			PeerACands:            req.Candidates,
			PeerBCands:            targetCands,
			BindLifetimeMs:        15000,
			SteadyStateLifetimeMs: 600000,
		})
		if !armResp.OK {
			continue
		}
		tResp, _ := s.targetLn.HandleRelay(ctx, link.RelayControl{
			Role:           "target",
			VNI:            vni,
			Token:          tokB,
			PunchToken:     punchTok,
			RelayCands:     prCands,
			BindLifetimeMs: 15000,
		})
		if !tResp.OK {
			if cleanup != nil {
				cleanup()
			}
			continue
		}
		off := link.RelayOffer{
			Name:          pr.name,
			VNI:           vni,
			Token:         tokA,
			PunchToken:    punchTok,
			TargetHostKey: s.targetKeyLine,
			Candidates:    prCands,
		}
		if onOffer != nil {
			emitted++
			if !onOffer(off) {
				return link.RelayResp{OK: true}, nil
			}
		} else {
			offers = append(offers, off)
		}
	}
	if onOffer != nil {
		if emitted == 0 {
			return link.RelayResp{OK: false, Code: link.ErrCodeNoRelay, Error: "no eligible peer relays"}, nil
		}
		return link.RelayResp{OK: true}, nil
	}
	if len(offers) == 0 {
		return link.RelayResp{OK: false, Code: link.ErrCodeNoRelay, Error: "no eligible peer relays"}, nil
	}
	return link.RelayResp{OK: true, Relays: offers}, nil
}

// ── Network Fault Injection Helpers ─────────────────────────────────────────

// SetDirectImpairment applies imp symmetrically between all client sockets and
// targetEP without affecting peer-relay or STUN flows.
func (s *linkSim) SetDirectImpairment(imp natlab.Impairment) {
	s.SetDirectAsymmetricImpairment(imp, imp)
}

// SetDirectAsymmetricImpairment applies uplink to client->target datagrams and
// downlink to target->client datagrams.
func (s *linkSim) SetDirectAsymmetricImpairment(uplink, downlink natlab.Impairment) {
	peerAddr := s.targetEP.PublicAddr()
	peerV6 := s.targetEP.V6Addr()
	s.mu.Lock()
	s.clientPeerImp[peerAddr] = uplink
	if peerV6.IsValid() {
		s.clientPeerImp[peerV6] = uplink
	}
	s.peerToClientImp[s.targetEP] = downlink
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	s.mu.Unlock()
	for _, cep := range eps {
		cep.SetPeerImpairment(peerAddr, uplink)
		if peerV6.IsValid() {
			cep.SetPeerImpairment(peerV6, uplink)
		}
		s.targetEP.SetPeerImpairment(cep.PublicAddr(), downlink)
		if cv6 := cep.V6Addr(); cv6.IsValid() {
			s.targetEP.SetPeerImpairment(cv6, downlink)
		}
	}
}

// BlackholeDirect silently drops 100% of direct UDP datagrams between client
// and target while keeping STUN and peer-relay paths intact.
func (s *linkSim) BlackholeDirect(on bool) {
	if on {
		s.SetDirectImpairment(natlab.Impairment{LossRate: 1.0})
	} else {
		s.SetDirectImpairment(natlab.Impairment{Latency: s.opts.directLatency})
	}
}

// SetPeerRelayImpairment applies imp symmetrically between all client sockets
// and the given peer relay endpoint.
func (s *linkSim) SetPeerRelayImpairment(pr *simPeerRelay, imp natlab.Impairment) {
	s.SetPeerRelayAsymmetricImpairment(pr, imp, imp)
}

// SetPeerRelayAsymmetricImpairment applies uplink to client->pr datagrams and
// downlink to pr->client datagrams.
func (s *linkSim) SetPeerRelayAsymmetricImpairment(pr *simPeerRelay, uplink, downlink natlab.Impairment) {
	peerAddr := pr.ep.PublicAddr()
	s.mu.Lock()
	s.clientPeerImp[peerAddr] = uplink
	s.peerToClientImp[pr.ep] = downlink
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	s.mu.Unlock()
	for _, cep := range eps {
		cep.SetPeerImpairment(peerAddr, uplink)
		pr.ep.SetPeerImpairment(cep.PublicAddr(), downlink)
	}
}

// BlackholePeerRelay silently drops 100% of datagrams to/from pr.
func (s *linkSim) BlackholePeerRelay(pr *simPeerRelay, on bool) {
	pr.ep.Blackhole(on)
}

// RebindClientSockets roams all active client NAT endpoints to fresh external
// IPs, preserving per-peer impairments for their new addresses.
func (s *linkSim) RebindClientSockets() {
	s.mu.Lock()
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	peerImps := make(map[*natlab.Endpoint]natlab.Impairment, len(s.peerToClientImp))
	for k, v := range s.peerToClientImp {
		peerImps[k] = v
	}
	s.mu.Unlock()
	for _, cep := range eps {
		cep.Rebind()
		newAddr := cep.PublicAddr()
		for peerEP, imp := range peerImps {
			peerEP.SetPeerImpairment(newAddr, imp)
		}
	}
}

// SwitchCallerNAT dynamically transitions all active and future client sockets
// to the given IPv4 NAT kind (allocating fresh external IPs and dropping stale
// routes/pinholes).
func (s *linkSim) SwitchCallerNAT(kind natlab.NATKind) {
	s.mu.Lock()
	s.callerNAT = kind
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	peerImps := make(map[*natlab.Endpoint]natlab.Impairment, len(s.peerToClientImp))
	for k, v := range s.peerToClientImp {
		peerImps[k] = v
	}
	s.mu.Unlock()
	for _, cep := range eps {
		cep.SwitchNAT(kind)
		newAddr := cep.PublicAddr()
		for peerEP, imp := range peerImps {
			peerEP.SetPeerImpairment(newAddr, imp)
		}
	}
}

// SwitchTargetNAT dynamically transitions targetEP to the given IPv4 NAT kind.
func (s *linkSim) SwitchTargetNAT(kind natlab.NATKind) {
	oldAddr := s.targetEP.PublicAddr()
	s.targetEP.SwitchNAT(kind)
	newAddr := s.targetEP.PublicAddr()
	s.mu.Lock()
	s.targetNAT = kind
	uplink, hasUplink := s.clientPeerImp[oldAddr]
	if hasUplink {
		delete(s.clientPeerImp, oldAddr)
		s.clientPeerImp[newAddr] = uplink
	}
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	s.mu.Unlock()
	if hasUplink {
		for _, cep := range eps {
			cep.ClearPeerImpairment(oldAddr)
			cep.SetPeerImpairment(newAddr, uplink)
		}
	}
}

// BlackholeCallerIPv4 enables or disables an IPv4-only blackhole on all active
// and future client sockets.
func (s *linkSim) BlackholeCallerIPv4(on bool) {
	s.mu.Lock()
	s.callerV4Blackhole = on
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	s.mu.Unlock()
	for _, cep := range eps {
		cep.BlackholeIPv4(on)
	}
}

// BlackholeCallerIPv6 enables or disables an IPv6-only blackhole on all active
// and future client sockets.
func (s *linkSim) BlackholeCallerIPv6(on bool) {
	s.mu.Lock()
	s.callerV6Blackhole = on
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	s.mu.Unlock()
	for _, cep := range eps {
		cep.BlackholeIPv6(on)
	}
}

// RebindCallerIPv6 roams IPv6 addresses on all active client sockets (when IPv6
// is enabled), updating per-peer impairments for the new IPv6 addresses.
func (s *linkSim) RebindCallerIPv6() {
	s.mu.Lock()
	enabled := s.callerV6Enabled
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	peerImps := make(map[*natlab.Endpoint]natlab.Impairment, len(s.peerToClientImp))
	for k, v := range s.peerToClientImp {
		peerImps[k] = v
	}
	s.mu.Unlock()
	if !enabled {
		return
	}
	for _, cep := range eps {
		newV6 := cep.RebindIPv6(s.opts.v6StatefulFirewall)
		for peerEP, imp := range peerImps {
			peerEP.SetPeerImpairment(newV6, imp)
		}
	}
}

// SetCallerIPv6 dynamically enables or disables IPv6 on all active and future
// client sockets.
func (s *linkSim) SetCallerIPv6(enabled bool) {
	s.mu.Lock()
	s.callerV6Enabled = enabled
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	peerImps := make(map[*natlab.Endpoint]natlab.Impairment, len(s.peerToClientImp))
	for k, v := range s.peerToClientImp {
		peerImps[k] = v
	}
	s.mu.Unlock()
	for _, cep := range eps {
		if enabled {
			if !cep.V6Addr().IsValid() {
				newV6 := cep.EnableIPv6(s.opts.v6StatefulFirewall)
				for peerEP, imp := range peerImps {
					peerEP.SetPeerImpairment(newV6, imp)
				}
			}
		} else {
			cep.DisableIPv6()
		}
	}
}

// EnableCallerNAT64 configures (or disables, when prefix is invalid) NAT64 on
// all active and future client sockets.
func (s *linkSim) EnableCallerNAT64(prefix netip.Prefix, kind natlab.NATKind) {
	s.mu.Lock()
	s.callerNAT64Prefix = prefix
	s.callerNAT64Kind = kind
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	s.mu.Unlock()
	for _, cep := range eps {
		if prefix.IsValid() {
			cep.EnableNAT64(prefix, kind)
		} else {
			cep.DisableNAT64()
		}
	}
}

// TriggerProbe delivers a Probe signal to dial.Config.Probe.
func (s *linkSim) TriggerProbe() {
	select {
	case s.probeCh <- struct{}{}:
	default:
	}
}

// TriggerNetChange delivers a NetChange event to dial.Config.Subscribe.
func (s *linkSim) TriggerNetChange(reason link.NetChangeReason, fp string) {
	select {
	case s.netChangeCh <- link.NetChange{Reason: reason, Fingerprint: fp}:
	default:
	}
}

// ── Route & Stats Inspection ────────────────────────────────────────────────

func (s *linkSim) recordRelaySignal(exclude, eligibleEnabled []string, noEligible bool) {
	rec := relaySignalRecord{
		Exclude:         slices.Clone(exclude),
		EligibleEnabled: eligibleEnabled,
		NoEligibleRelay: noEligible,
	}
	s.mu.Lock()
	s.relaySignals = append(s.relaySignals, rec)
	s.mu.Unlock()
}

func (s *linkSim) RelaySignals() []relaySignalRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.relaySignals)
}

func (s *linkSim) RouteHistory() []link.Route {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.routes)
}

func (s *linkSim) CurrentRoute() link.Route {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.routes) == 0 {
		return link.Route{}
	}
	return s.routes[len(s.routes)-1]
}

func (s *linkSim) RouteCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.routes)
}

func (s *linkSim) LinkStateHistory() []bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.linkStates)
}

func (s *linkSim) ReconnectHistory() []link.ReconnectStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reconnects)
}

func (s *linkSim) WaitForBackoffCount(minBackoffs int, timeout time.Duration) (int, bool) {
	deadline := time.Now().Add(timeout)
	for {
		s.mu.Lock()
		n := 0
		for _, st := range s.reconnects {
			if st.Phase == "backoff" {
				n++
			}
		}
		s.mu.Unlock()
		if n >= minBackoffs {
			return n, true
		}
		if time.Now().After(deadline) {
			return n, false
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (s *linkSim) WaitForLinkState(afterIdx int, want bool, timeout time.Duration) (int, bool) {
	deadline := time.Now().Add(timeout)
	for {
		s.mu.Lock()
		for i := afterIdx; i < len(s.linkStates); i++ {
			if s.linkStates[i] == want {
				s.mu.Unlock()
				return i, true
			}
		}
		s.mu.Unlock()
		if time.Now().After(deadline) {
			return -1, false
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (s *linkSim) WaitForRoute(timeout time.Duration, afterIdx int, wantKinds ...string) (link.Route, bool) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		s.mu.Lock()
		for i := afterIdx; i < len(s.routes); i++ {
			rt := s.routes[i]
			if slices.Contains(wantKinds, rt.Kind) {
				s.mu.Unlock()
				return rt, true
			}
		}
		s.mu.Unlock()
		select {
		case <-s.routeNotify:
		case <-deadline.C:
			return link.Route{}, false
		}
	}
}

// WaitForCurrentRoute waits until the most recent route's Kind is one of wantKinds.
func (s *linkSim) WaitForCurrentRoute(timeout time.Duration, wantKinds ...string) (link.Route, bool) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		s.mu.Lock()
		if len(s.routes) > 0 {
			cur := s.routes[len(s.routes)-1]
			if slices.Contains(wantKinds, cur.Kind) {
				s.mu.Unlock()
				return cur, true
			}
		}
		s.mu.Unlock()
		select {
		case <-s.routeNotify:
		case <-deadline.C:
			return link.Route{}, false
		}
	}
}

func (s *linkSim) ClientStatsTo(dst netip.AddrPort) natlab.FlowStats {
	s.mu.Lock()
	clientIPs := make(map[netip.Addr]bool, len(s.clientEPs)*2)
	for _, ep := range s.clientEPs {
		clientIPs[ep.PublicAddr().Addr().Unmap()] = true
		if v6 := ep.V6Addr(); v6.IsValid() {
			clientIPs[v6.Addr().Unmap()] = true
		}
	}
	s.mu.Unlock()
	var sum natlab.FlowStats
	for k, v := range s.wan.Stats() {
		if k.Dst == dst && clientIPs[k.Src.Addr().Unmap()] {
			sum.DeliveredPackets += v.DeliveredPackets
			sum.DeliveredBytes += v.DeliveredBytes
			sum.DroppedPackets += v.DroppedPackets
			sum.DroppedBytes += v.DroppedBytes
		}
	}
	return sum
}

// ── Bidirectional Byte-Integrity Framed Stream Driver ───────────────────────

var frameMagic = [4]byte{'T', 'N', 'L', 'K'}

const frameHeaderLen = 4 + 8 + 4 // magic(4) + seq(8) + len(4)
const frameTrailerLen = 4        // crc32(4)

func encodeFrame(seq uint64, payload []byte) []byte {
	buf := make([]byte, frameHeaderLen+len(payload)+frameTrailerLen)
	copy(buf[0:4], frameMagic[:])
	binary.BigEndian.PutUint64(buf[4:12], seq)
	binary.BigEndian.PutUint32(buf[12:16], uint32(len(payload)))
	copy(buf[16:16+len(payload)], payload)
	sum := crc32.ChecksumIEEE(buf[0 : 16+len(payload)])
	binary.BigEndian.PutUint32(buf[16+len(payload):], sum)
	return buf
}

func makeDeterministicPayload(seq uint64, size int) []byte {
	b := make([]byte, size)
	x := seq*6364136223846793005 + 1442695040888963407
	for i := range b {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		b[i] = byte(x)
	}
	return b
}

type streamDriver struct {
	conn net.Conn

	mu           sync.Mutex
	nextSendSeq  uint64
	nextRecvSeq  uint64
	bytesEchoed  uint64
	lastAckAt    time.Time
	integrityErr error
	ackNotify    chan struct{}

	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
	started  bool
	writeMu  sync.Mutex
}

func newStreamDriver(conn net.Conn) *streamDriver {
	return &streamDriver{
		conn:      conn,
		lastAckAt: time.Now(),
		ackNotify: make(chan struct{}, 64),
		stopCh:    make(chan struct{}),
	}
}

// StartReader starts the continuous reader goroutine that verifies every
// echoed frame in strict monotonic sequence with zero byte loss, duplication,
// reordering, or corruption.
func (d *streamDriver) StartReader() {
	d.mu.Lock()
	if d.started {
		d.mu.Unlock()
		return
	}
	d.started = true
	d.mu.Unlock()

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		hdr := make([]byte, frameHeaderLen)
		for {
			if _, err := io.ReadFull(d.conn, hdr); err != nil {
				return
			}
			if !bytes.Equal(hdr[0:4], frameMagic[:]) {
				d.recordIntegrityErr(fmt.Errorf("frame magic mismatch: got %x want %x", hdr[0:4], frameMagic[:]))
				return
			}
			seq := binary.BigEndian.Uint64(hdr[4:12])
			plen := binary.BigEndian.Uint32(hdr[12:16])
			if plen > 1<<20 {
				d.recordIntegrityErr(fmt.Errorf("frame seq=%d implausible payload len=%d", seq, plen))
				return
			}
			body := make([]byte, int(plen)+frameTrailerLen)
			if _, err := io.ReadFull(d.conn, body); err != nil {
				return
			}
			payload := body[:plen]
			gotCRC := binary.BigEndian.Uint32(body[plen:])
			h := crc32.NewIEEE()
			_, _ = h.Write(hdr)
			_, _ = h.Write(payload)
			if wantCRC := h.Sum32(); gotCRC != wantCRC {
				d.recordIntegrityErr(fmt.Errorf("frame seq=%d crc32 mismatch: got %08x want %08x", seq, gotCRC, wantCRC))
				return
			}

			d.mu.Lock()
			wantSeq := d.nextRecvSeq
			if seq != wantSeq {
				d.mu.Unlock()
				d.recordIntegrityErr(fmt.Errorf("frame sequence mismatch: got seq=%d want seq=%d (loss/dup/reorder)", seq, wantSeq))
				return
			}
			wantPayload := makeDeterministicPayload(seq, int(plen))
			if !bytes.Equal(payload, wantPayload) {
				d.mu.Unlock()
				d.recordIntegrityErr(fmt.Errorf("frame seq=%d payload byte corruption", seq))
				return
			}
			d.nextRecvSeq++
			d.bytesEchoed += uint64(frameHeaderLen + int(plen) + frameTrailerLen)
			d.lastAckAt = time.Now()
			d.mu.Unlock()
			select {
			case d.ackNotify <- struct{}{}:
			default:
			}
		}
	}()
}

func (d *streamDriver) recordIntegrityErr(err error) {
	d.mu.Lock()
	if d.integrityErr == nil {
		d.integrityErr = err
	}
	d.mu.Unlock()
	select {
	case d.ackNotify <- struct{}{}:
	default:
	}
}

func (d *streamDriver) IntegrityErr() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.integrityErr
}

func (d *streamDriver) Stats() (sent, acked, bytesEchoed uint64, lastAck time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.nextSendSeq, d.nextRecvSeq, d.bytesEchoed, d.lastAckAt
}

// SendFrame writes one integrity-checked frame and returns its sequence number.
func (d *streamDriver) SendFrame(payloadSize int) (uint64, error) {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	d.mu.Lock()
	seq := d.nextSendSeq
	d.nextSendSeq++
	d.mu.Unlock()
	frame := encodeFrame(seq, makeDeterministicPayload(seq, payloadSize))
	_, err := d.conn.Write(frame)
	return seq, err
}

// WaitAcked waits until at least targetCount frames have been echoed and
// verified with zero integrity errors.
func (d *streamDriver) WaitAcked(targetCount uint64, timeout time.Duration) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		d.mu.Lock()
		err := d.integrityErr
		acked := d.nextRecvSeq
		d.mu.Unlock()
		if err != nil {
			return err
		}
		if acked >= targetCount {
			return nil
		}
		select {
		case <-d.ackNotify:
		case <-deadline.C:
			d.mu.Lock()
			sent := d.nextSendSeq
			acked = d.nextRecvSeq
			err = d.integrityErr
			d.mu.Unlock()
			if err != nil {
				return err
			}
			return fmt.Errorf("timed out after %s waiting for acked>=%d (sent=%d acked=%d)", timeout, targetCount, sent, acked)
		}
	}
}

// StartContinuousWriter continuously writes integrity-checked frames every
// interval until stop() is called or Write returns an error.
func (d *streamDriver) StartContinuousWriter(interval time.Duration, payloadSize int) func() {
	d.StartReader()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-d.stopCh:
				return
			case <-ticker.C:
				if _, err := d.SendFrame(payloadSize); err != nil {
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stop)
			<-done
		})
	}
}

func (d *streamDriver) Close() {
	d.stopOnce.Do(func() {
		close(d.stopCh)
	})
}

func (d *streamDriver) WaitReader() {
	d.wg.Wait()
}

// ── Shared Helpers ──────────────────────────────────────────────────────────

func srflxCand(ap netip.AddrPort) link.Candidate {
	return link.Candidate{Type: "srflx", Host: ap.Addr().String(), Port: int(ap.Port())}
}

func hostCand(ap netip.AddrPort) link.Candidate {
	return link.Candidate{Type: "host", Host: ap.Addr().String(), Port: int(ap.Port())}
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
