// Package mdns implements stdlib-only mDNS LAN peer discovery for tunn.sh, in
// the spirit of iroh's swarm-discovery.
//
// # Privacy & Authentication
//
// Plaintext room names and node names never appear on the wire. Each node
// advertises DNS-SD records under _tunn._udp.local. carrying:
//   - a 128-bit room-derived hash (RoomToken, in TXT "rm=<hex>"),
//   - a 128-bit room-and-node-derived hash (PeerTag, as the instance label),
//   - its ed25519 host public key (in TXT "pk=<base64url>") for QUIC cert pinning,
//   - its local QUIC IP:Port candidates (SRV + A / AAAA), and
//   - an optional resume flag (TXT "r=1").
//
// Off-relay direct-link admission uses a separate domain-separated hash
// (LANAuthToken) that is never sent over mDNS, so a passive LAN observer cannot
// derive it without knowing the room name.
//
// # Roles & Adaptive Rate Control
//
// Nodes advertise (Advertise: true) and listen; dial clients default to passive
// listen (Advertise: false) to save mobile battery and avoid multicast chatter.
//
// Unsolicited advertisements follow an adaptive exponential backoff:
//   - On start or local record change (e.g. a network switch), the service
//     announces after InitialInterval (default 1s) and doubles the interval on
//     each repeat (1s → 2s → 4s → 8s → 16s → 32s → 60s), capped at MaxInterval
//     (default 60s).
//   - Incoming queries trigger a jittered response (up to ResponseJitter,
//     default 100ms) subject to a per-service MinResponseGap (default 1s) so a
//     query flood can never amplify into multicast spam.
//   - On shutdown or when the local record is cleared, a single RFC 6762
//     goodbye packet (TTL=0) is sent so peers evict the stale entry promptly.
package mdns

import (
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"net/netip"
	"sync"
	"time"
)

const (
	defaultInitialInterval = 1 * time.Second
	defaultMaxInterval     = 60 * time.Second
	defaultMinResponseGap  = 1 * time.Second
	defaultResponseJitter  = 100 * time.Millisecond
)

// Config configures a Service.
type Config struct {
	// Advertise controls whether this Service broadcasts its own Peer record
	// and answers incoming queries. Clients leave it false (passive listen);
	// nodes set it true.
	Advertise bool

	// Transports injects the multicast transports (e.g. from NewHub().Join() in
	// tests). Nil opens real IPv4 (224.0.0.251:5353) and IPv6 ([ff02::fb]:5353)
	// multicast sockets via ListenMulticast.
	Transports []Transport

	// Adaptive rate-control parameters. Zero values use package defaults.
	InitialInterval time.Duration
	MaxInterval     time.Duration
	MinResponseGap  time.Duration
	// ResponseJitter bounds random delay before answering a query. Set < 0 to
	// disable jitter in deterministic tests; 0 uses defaultResponseJitter.
	ResponseJitter time.Duration

	// OnPeer, when non-nil, is invoked when a peer is discovered or updated.
	OnPeer func(Peer)
}

type cachedPeer struct {
	peer      Peer
	expiresAt time.Time
}

type peerKey struct {
	roomToken string
	peerTag   string
}

type readerGroup struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Service runs mDNS advertisement (when Advertise is true) and passive peer
// discovery over one or more multicast Transports.
type Service struct {
	cfg              Config
	customTransports bool

	reloadMu    sync.Mutex
	mu          sync.Mutex
	transports  []Transport
	runCtx      context.Context
	readers     *readerGroup
	isClosed    bool
	self        Peer
	hasSelf     bool
	lastSent    time.Time
	peers       map[peerKey]cachedPeer
	waiters     map[peerKey][]chan Peer
	announceNow chan struct{}
	queryHit    chan struct{}

	closed    chan struct{}
	closeOnce sync.Once
}

// New constructs a Service. If cfg.Transports is empty, it joins the real IPv4
// and IPv6 mDNS multicast groups.
func New(cfg Config) (*Service, error) {
	if cfg.InitialInterval <= 0 {
		cfg.InitialInterval = defaultInitialInterval
	}
	if cfg.MaxInterval <= 0 {
		cfg.MaxInterval = defaultMaxInterval
	}
	if cfg.MaxInterval < cfg.InitialInterval {
		cfg.MaxInterval = cfg.InitialInterval
	}
	if cfg.MinResponseGap <= 0 {
		cfg.MinResponseGap = defaultMinResponseGap
	}
	if cfg.ResponseJitter == 0 {
		cfg.ResponseJitter = defaultResponseJitter
	}
	trs := append([]Transport(nil), cfg.Transports...)
	custom := len(trs) > 0
	if !custom {
		var err error
		trs, err = ListenMulticast()
		if err != nil {
			return nil, err
		}
	}
	return &Service{
		cfg:              cfg,
		customTransports: custom,
		transports:       trs,
		peers:            map[peerKey]cachedPeer{},
		waiters:          map[peerKey][]chan Peer{},
		announceNow:      make(chan struct{}, 1),
		queryHit:         make(chan struct{}, 1),
		closed:           make(chan struct{}),
	}, nil
}

// SetSelf sets or updates the local node's advertised Peer record. When p is
// not Valid(), any previous advertisement is cleared and a goodbye packet is
// sent. When Advertise is false, SetSelf still records the local PeerTag so
// self-echoes are ignored, without broadcasting.
func (s *Service) SetSelf(p Peer) {
	if p.TTL == 0 && p.Valid() {
		p.TTL = DefaultTTL
	}
	var goodbye *Peer
	s.mu.Lock()
	if !p.Valid() {
		if s.hasSelf && s.cfg.Advertise {
			prev := s.self
			prev.TTL = 0
			goodbye = &prev
		}
		s.self = Peer{}
		s.hasSelf = false
		s.mu.Unlock()
		if goodbye != nil {
			s.sendPeer(*goodbye, true)
		}
		return
	}
	// Copy Addrs slice so caller mutations cannot race.
	cp := p
	cp.Addrs = append([]netip.Addr(nil), p.Addrs...)
	s.self = cp
	s.hasSelf = true
	s.mu.Unlock()

	if s.cfg.Advertise {
		select {
		case s.announceNow <- struct{}{}:
		default:
		}
	}
}

func (s *Service) startReaders(parent context.Context, trs []Transport) *readerGroup {
	rctx, rcancel := context.WithCancel(parent)
	done := make(chan struct{})
	var wg sync.WaitGroup
	for _, tr := range trs {
		wg.Add(1)
		go func(tr Transport) {
			defer wg.Done()
			s.readLoop(rctx, tr)
		}(tr)
	}
	go func() {
		wg.Wait()
		close(done)
	}()
	return &readerGroup{cancel: rcancel, done: done}
}

// Run runs the multicast receive loops and (when Advertise is true) the
// adaptive announcement loop until ctx is cancelled or Close is called.
func (s *Service) Run(ctx context.Context) {
	s.reloadMu.Lock()
	s.mu.Lock()
	if !s.isClosed {
		s.runCtx = ctx
		s.readers = s.startReaders(ctx, s.transports)
	}
	s.mu.Unlock()
	s.reloadMu.Unlock()

	var announceWG sync.WaitGroup
	if s.cfg.Advertise {
		announceWG.Add(1)
		go func() {
			defer announceWG.Done()
			s.announceLoop(ctx)
		}()
	}
	select {
	case <-ctx.Done():
	case <-s.closed:
	}
	_ = s.Close()
	announceWG.Wait()
}

// Reload re-opens multicast sockets across the current active LAN interfaces
// (via ListenMulticast) and swaps them into the running Service. When custom
// Transports were injected via Config.Transports, Reload is a no-op.
func (s *Service) Reload() error {
	if s.customTransports {
		return nil
	}
	trs, err := ListenMulticast()
	if err != nil {
		return err
	}
	return s.ReloadTransports(trs)
}

// ReloadTransports cleanly swaps the Service's active multicast transports,
// stopping old reader goroutines, starting new reader goroutines for
// newTransports, and triggering an immediate re-announcement when Advertise is
// enabled.
func (s *Service) ReloadTransports(newTransports []Transport) error {
	if len(newTransports) == 0 {
		return errors.New("mdns: reload requires at least one transport")
	}
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	s.mu.Lock()
	if s.isClosed {
		s.mu.Unlock()
		for _, tr := range newTransports {
			_ = tr.Close()
		}
		return net.ErrClosed
	}
	oldTransports := s.transports
	oldReaders := s.readers
	next := append([]Transport(nil), newTransports...)
	s.transports = next
	if s.runCtx != nil {
		s.readers = s.startReaders(s.runCtx, next)
	}
	s.mu.Unlock()

	if oldReaders != nil {
		oldReaders.cancel()
	}
	for _, tr := range oldTransports {
		_ = tr.Close()
	}
	if oldReaders != nil {
		<-oldReaders.done
	}

	if s.cfg.Advertise {
		select {
		case s.announceNow <- struct{}{}:
		default:
		}
	}
	return nil
}

func (s *Service) snapshotTransports() []Transport {
	s.mu.Lock()
	trs := append([]Transport(nil), s.transports...)
	s.mu.Unlock()
	return trs
}

// Query sends a single mDNS PTR query for _tunn._udp.local. on all transports.
func (s *Service) Query() {
	pkt := EncodeQuery(ServiceType)
	for _, tr := range s.snapshotTransports() {
		_, _ = tr.WriteTo(pkt, tr.GroupAddr())
	}
}

// Lookup returns a discovered Peer matching (roomToken, peerTag). If not yet
// cached, it sends a PTR query and waits until a matching advertisement arrives
// or ctx expires.
func (s *Service) Lookup(ctx context.Context, roomToken, peerTag string) (Peer, bool) {
	if roomToken == "" || peerTag == "" {
		return Peer{}, false
	}
	key := peerKey{roomToken: roomToken, peerTag: peerTag}
	now := time.Now()

	s.mu.Lock()
	if cp, ok := s.peers[key]; ok && now.Before(cp.expiresAt) {
		p := cp.peer
		s.mu.Unlock()
		return p, true
	}
	ch := make(chan Peer, 1)
	s.waiters[key] = append(s.waiters[key], ch)
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		ws := s.waiters[key]
		for i, w := range ws {
			if w == ch {
				s.waiters[key] = append(ws[:i], ws[i+1:]...)
				break
			}
		}
		if len(s.waiters[key]) == 0 {
			delete(s.waiters, key)
		}
		s.mu.Unlock()
	}()

	s.Query()
	retry := time.NewTicker(s.cfg.InitialInterval)
	defer retry.Stop()
	for {
		select {
		case p := <-ch:
			return p, true
		case <-retry.C:
			s.Query()
		case <-ctx.Done():
			return Peer{}, false
		case <-s.closed:
			return Peer{}, false
		}
	}
}

// Peers returns all live (non-expired) discovered peers. If roomToken is
// non-empty, only peers matching roomToken are returned.
func (s *Service) Peers(roomToken string) []Peer {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Peer
	for k, cp := range s.peers {
		if now.After(cp.expiresAt) {
			delete(s.peers, k)
			continue
		}
		if roomToken != "" && k.roomToken != roomToken {
			continue
		}
		out = append(out, cp.peer)
	}
	return out
}

// Close stops the Service, sends a goodbye packet if advertising, and closes
// all transports. Idempotent.
func (s *Service) Close() error {
	s.closeOnce.Do(func() {
		s.reloadMu.Lock()
		s.mu.Lock()
		var goodbye *Peer
		if s.hasSelf && s.cfg.Advertise {
			g := s.self
			g.TTL = 0
			goodbye = &g
		}
		s.isClosed = true
		trs := s.transports
		rg := s.readers
		s.mu.Unlock()

		if goodbye != nil {
			pkt, err := EncodeResponse(*goodbye)
			if err == nil {
				for _, tr := range trs {
					_, _ = tr.WriteTo(pkt, tr.GroupAddr())
				}
			}
		}
		close(s.closed)
		if rg != nil {
			rg.cancel()
		}
		for _, tr := range trs {
			_ = tr.Close()
		}
		s.reloadMu.Unlock()
		if rg != nil {
			<-rg.done
		}
	})
	return nil
}

func (s *Service) readLoop(ctx context.Context, tr Transport) {
	buf := make([]byte, 4096)
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.closed:
			return
		default:
		}
		n, _, err := tr.ReadFrom(buf)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-s.closed:
				return
			default:
				continue
			}
		}
		s.handlePacket(buf[:n])
	}
}

func (s *Service) handlePacket(pkt []byte) {
	isQuery, queries, peers, err := DecodePacket(pkt)
	if err != nil {
		return
	}
	if isQuery {
		if !s.cfg.Advertise {
			return
		}
		for _, q := range queries {
			if q == ServiceType {
				select {
				case s.queryHit <- struct{}{}:
				default:
				}
				return
			}
		}
		return
	}

	now := time.Now()
	for _, p := range peers {
		s.recordPeer(p, now)
	}
}

func (s *Service) recordPeer(p Peer, now time.Time) {
	key := peerKey{roomToken: p.RoomToken, peerTag: p.PeerTag}
	var toNotify []chan Peer
	var onPeer func(Peer)

	s.mu.Lock()
	if s.hasSelf && s.self.PeerTag == p.PeerTag && s.self.RoomToken == p.RoomToken {
		s.mu.Unlock()
		return
	}
	if p.TTL == 0 {
		delete(s.peers, key)
		s.mu.Unlock()
		return
	}
	exp := now.Add(time.Duration(p.TTL) * time.Second)
	s.peers[key] = cachedPeer{peer: p, expiresAt: exp}
	if ws := s.waiters[key]; len(ws) > 0 {
		toNotify = append(toNotify, ws...)
	}
	onPeer = s.cfg.OnPeer
	s.mu.Unlock()

	for _, ch := range toNotify {
		select {
		case ch <- p:
		default:
		}
	}
	if onPeer != nil {
		onPeer(p)
	}
}

func (s *Service) announceLoop(ctx context.Context) {
	interval := s.cfg.InitialInterval
	timer := time.NewTimer(interval)
	defer timer.Stop()

	// Announce immediately if SetSelf was already called before Run.
	s.tryAnnounce(false)

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.closed:
			return
		case <-s.announceNow:
			// Record updated: reset backoff and announce promptly (still
			// honoring MinResponseGap to prevent floods).
			interval = s.cfg.InitialInterval
			s.tryAnnounce(false)
			resetTimer(timer, interval)
		case <-s.queryHit:
			// Incoming query: apply RFC 6762 jitter, then rate-limited reply.
			if s.cfg.ResponseJitter > 0 {
				delay := time.Duration(rand.Int64N(int64(s.cfg.ResponseJitter)))
				if delay > 0 {
					jt := time.NewTimer(delay)
					select {
					case <-jt.C:
					case <-ctx.Done():
						jt.Stop()
						return
					case <-s.closed:
						jt.Stop()
						return
					}
				}
			}
			s.tryAnnounce(false)
		case <-timer.C:
			s.tryAnnounce(false)
			interval *= 2
			if interval > s.cfg.MaxInterval {
				interval = s.cfg.MaxInterval
			}
			timer.Reset(interval)
		}
	}
}

func (s *Service) tryAnnounce(force bool) {
	s.mu.Lock()
	if !s.hasSelf {
		s.mu.Unlock()
		return
	}
	now := time.Now()
	if !force && !s.lastSent.IsZero() && now.Sub(s.lastSent) < s.cfg.MinResponseGap {
		s.mu.Unlock()
		return
	}
	p := s.self
	s.lastSent = now
	s.mu.Unlock()

	s.sendPeer(p, force)
}

func (s *Service) sendPeer(p Peer, _ bool) {
	pkt, err := EncodeResponse(p)
	if err != nil {
		return
	}
	for _, tr := range s.snapshotTransports() {
		_, _ = tr.WriteTo(pkt, tr.GroupAddr())
	}
}

func resetTimer(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}
