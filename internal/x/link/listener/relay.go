package listener

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/cand"
	"tunn.sh/internal/x/link/internal/geneve"
	"tunn.sh/internal/x/netiface"
)

const (
	// relayBindLifetime bounds how long an unbound Geneve forwarding slot on R
	// waits for both peers to complete their 3-way anti-amplification bind
	// before it is reclaimed.
	relayBindLifetime = 15 * time.Second
	// relaySteadyStateLifetime bounds how long a bound Geneve forwarding slot
	// on R may remain completely idle before it is reclaimed.
	relaySteadyStateLifetime = 10 * time.Minute
	// relayMaxPairs bounds concurrently armed and active Geneve VNI slots on R,
	// so a busy or hostile room cannot exhaust relay state.
	relayMaxPairs = 32
	// relayMaxPendingChallenges caps concurrent uncompleted BindChallenge
	// entries per VNI slot (supporting multi-candidate races and roaming
	// re-binds without unbounded memory).
	relayMaxPendingChallenges = 8
	// relayChallengeTTL bounds how long a BindChallenge nonce stays valid.
	relayChallengeTTL = 5 * time.Second
	// relayBindTimeout bounds the target B's race to bind with R when
	// BindLifetimeMs is not specified in RelayControl.
	relayBindTimeout = 15 * time.Second
)

// relaySide names which peer of a Geneve VNI slot a bind token identifies.
type relaySide uint8

const (
	sideA relaySide = iota
	sideB
)

type pendingChallenge struct {
	addr        netip.AddrPort
	side        relaySide
	nonce       [link.GeneveNonceLen]byte
	expiresAt   time.Time
	sideBindSeq uint64
	sideDataSeq uint64
}

// relaySlot is one Geneve VNI forwarding slot armed on relay node R.
//
// Neither peer's UDP address is forwarded to until that peer proves live
// reachability via the 3-way anti-amplification bind (BindReq → BindChallenge
// → BindAnswer → BindAck). Once both sides are bound, GeneveProtoQUIC packets
// from addrA are forwarded in place to addrB (and vice versa) without touching
// the 8-byte Geneve header or terminating QUIC/TLS.
type relaySlot struct {
	vni                 uint32
	tokenA, tokenB      string
	peerACands          []link.Candidate
	peerBCands          []link.Candidate
	bindLifetime        time.Duration
	steadyStateLifetime time.Duration
	createdAt           time.Time

	lastActivity atomic.Int64 // unix nanos; updated lock-free on the hot path
	dataSeqA     atomic.Uint64
	dataSeqB     atomic.Uint64

	mu            sync.RWMutex
	addrA         netip.AddrPort
	addrB         netip.AddrPort
	udpA          *net.UDPAddr
	udpB          *net.UDPAddr
	boundA        bool
	boundB        bool
	bindSeqA      uint64
	bindSeqB      uint64
	lastNonceA    [link.GeneveNonceLen]byte
	hasLastNonceA bool
	lastNonceB    [link.GeneveNonceLen]byte
	hasLastNonceB bool
	pending       []pendingChallenge
}

func (s *relaySlot) isExpired(now time.Time) bool {
	s.mu.RLock()
	bothBound := s.boundA && s.boundB
	s.mu.RUnlock()
	if !bothBound {
		return now.Sub(s.createdAt) >= s.bindLifetime
	}
	last := time.Unix(0, s.lastActivity.Load())
	return now.Sub(last) >= s.steadyStateLifetime
}

// relayTable maps 24-bit Geneve VNIs to armed/active forwarding slots on R.
type relayTable struct {
	mu               sync.RWMutex
	slots            map[uint32]*relaySlot
	max              int
	defaultBindTTL   time.Duration
	defaultSteadyTTL time.Duration

	stopCh   chan struct{}
	stopOnce sync.Once
}

func newRelayTable(bindTTL, steadyTTL time.Duration, max int) *relayTable {
	if bindTTL <= 0 {
		bindTTL = relayBindLifetime
	}
	if steadyTTL <= 0 {
		steadyTTL = relaySteadyStateLifetime
	}
	if max <= 0 {
		max = relayMaxPairs
	}
	t := &relayTable{
		slots:            make(map[uint32]*relaySlot),
		max:              max,
		defaultBindTTL:   bindTTL,
		defaultSteadyTTL: steadyTTL,
		stopCh:           make(chan struct{}),
	}
	go t.sweepLoop()
	return t
}

func (t *relayTable) Close() {
	if t == nil {
		return
	}
	t.stopOnce.Do(func() { close(t.stopCh) })
}

func (t *relayTable) sweepLoop() {
	interval := t.defaultBindTTL / 4
	if interval > time.Second {
		interval = time.Second
	}
	if interval < 20*time.Millisecond {
		interval = 20 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-t.stopCh:
			return
		case <-ticker.C:
			t.sweep(time.Now())
		}
	}
}

func (t *relayTable) sweep(now time.Time) {
	t.mu.Lock()
	t.sweepLocked(now)
	t.mu.Unlock()
}

func (t *relayTable) sweepLocked(now time.Time) {
	for vni, s := range t.slots {
		if s.isExpired(now) {
			delete(t.slots, vni)
		}
	}
}

// install arms a Geneve forwarding slot for (vni, tokA, tokB). It returns
// false when the VNI or tokens are invalid, the VNI is already in use, or the
// live slot cap is reached.
func (t *relayTable) install(vni uint32, tokA, tokB string, aC, bC []link.Candidate, bindTTL, steadyTTL time.Duration) (*relaySlot, bool) {
	if vni == 0 || vni > link.GeneveMaxVNI ||
		tokA == "" || tokB == "" || tokA == tokB ||
		len(tokA) > link.GeneveMaxTokenLen || len(tokB) > link.GeneveMaxTokenLen {
		return nil, false
	}
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweepLocked(now)
	if len(t.slots) >= t.max {
		return nil, false
	}
	if _, exists := t.slots[vni]; exists {
		return nil, false
	}
	if bindTTL <= 0 {
		bindTTL = t.defaultBindTTL
	}
	if steadyTTL <= 0 {
		steadyTTL = t.defaultSteadyTTL
	}
	s := &relaySlot{
		vni:                 vni,
		tokenA:              tokA,
		tokenB:              tokB,
		peerACands:          aC,
		peerBCands:          bC,
		bindLifetime:        bindTTL,
		steadyStateLifetime: steadyTTL,
		createdAt:           now,
	}
	s.lastActivity.Store(now.UnixNano())
	t.slots[vni] = s
	return s, true
}

// remove deletes the slot for vni (used if HandleRelay's caller fails to send its OK).
func (t *relayTable) remove(vni uint32) {
	t.mu.Lock()
	delete(t.slots, vni)
	t.mu.Unlock()
}

// activeCount returns the number of live (non-expired) slots in the table.
func (t *relayTable) activeCount() int {
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweepLocked(now)
	return len(t.slots)
}

// valid reports whether tok belongs to any live slot (used by handleProbe so
// pinhole punch probes carrying a relay token are accepted).
func (t *relayTable) valid(tok string) bool {
	if t == nil || tok == "" {
		return false
	}
	now := time.Now()
	t.mu.RLock()
	defer t.mu.RUnlock()
	for _, s := range t.slots {
		if s.isExpired(now) {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(tok), []byte(s.tokenA)) == 1 ||
			subtle.ConstantTimeCompare([]byte(tok), []byte(s.tokenB)) == 1 {
			return true
		}
	}
	return false
}

// handleControl processes a GeneveProtoControl payload (BindReq or BindAnswer)
// destined for relay node R. It returns true when vni matched a live slot on R.
func (t *relayTable) handleControl(vni uint32, from net.Addr, payload []byte, writeTo func([]byte, net.Addr) (int, error)) bool {
	if len(payload) == 0 {
		return false
	}
	t.mu.RLock()
	slot := t.slots[vni]
	t.mu.RUnlock()
	if slot == nil {
		return false
	}
	now := time.Now()
	if slot.isExpired(now) {
		return false
	}
	fromAP, ok := geneve.UDPAddrPort(from)
	if !ok {
		return true
	}

	switch payload[0] {
	case link.GeneveBindReq:
		tok, ok := link.DecodeGeneveBindReq(payload)
		if !ok {
			return true
		}
		var side relaySide
		switch {
		case subtle.ConstantTimeCompare([]byte(tok), []byte(slot.tokenA)) == 1:
			side = sideA
		case subtle.ConstantTimeCompare([]byte(tok), []byte(slot.tokenB)) == 1:
			side = sideB
		default:
			return true
		}
		var nonce [link.GeneveNonceLen]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return true
		}
		slot.mu.Lock()
		var bindSeq, dataSeq uint64
		if side == sideA {
			bindSeq = slot.bindSeqA
			dataSeq = slot.dataSeqA.Load()
		} else {
			bindSeq = slot.bindSeqB
			dataSeq = slot.dataSeqB.Load()
		}
		// Prune expired pending challenges and replace any existing one for
		// the same (addr, side), reusing its nonce when (bindSeq, dataSeq) is
		// unchanged so BindReq retries on RTT > bindInitialBackoff do not
		// invalidate an in-flight BindAnswer and drop pipelined QUIC Initials.
		kept := slot.pending[:0]
		for _, pc := range slot.pending {
			if now.After(pc.expiresAt) {
				continue
			}
			if pc.addr == fromAP && pc.side == side {
				if pc.sideBindSeq == bindSeq && pc.sideDataSeq == dataSeq {
					nonce = pc.nonce
				}
				continue
			}
			kept = append(kept, pc)
		}
		if len(kept) >= relayMaxPendingChallenges {
			kept = kept[1:]
		}
		slot.pending = append(kept, pendingChallenge{
			addr:        fromAP,
			side:        side,
			nonce:       nonce,
			expiresAt:   now.Add(relayChallengeTTL),
			sideBindSeq: bindSeq,
			sideDataSeq: dataSeq,
		})
		slot.mu.Unlock()
		slot.lastActivity.Store(now.UnixNano())
		if chal := link.EncodeGeneveBindChallenge(vni, nonce); chal != nil {
			_, _ = writeTo(chal, from)
		}
		return true

	case link.GeneveBindAnswer:
		nonce, tok, ok := link.DecodeGeneveBindAnswer(payload)
		if !ok {
			return true
		}
		var tokSide relaySide
		switch {
		case subtle.ConstantTimeCompare([]byte(tok), []byte(slot.tokenA)) == 1:
			tokSide = sideA
		case subtle.ConstantTimeCompare([]byte(tok), []byte(slot.tokenB)) == 1:
			tokSide = sideB
		default:
			return true
		}
		var (
			matched   bool
			resend    bool
			matchedPC pendingChallenge
		)
		slot.mu.Lock()
		for i, pc := range slot.pending {
			if now.After(pc.expiresAt) {
				continue
			}
			if pc.addr == fromAP && pc.side == tokSide && subtle.ConstantTimeCompare(pc.nonce[:], nonce[:]) == 1 {
				matched = true
				matchedPC = pc
				// Remove consumed challenge.
				slot.pending = append(slot.pending[:i], slot.pending[i+1:]...)
				break
			}
		}
		if matched {
			if matchedPC.side == sideA {
				if slot.boundA && fromAP != slot.addrA &&
					(matchedPC.sideBindSeq != slot.bindSeqA || matchedPC.sideDataSeq != slot.dataSeqA.Load()) {
					slot.mu.Unlock()
					return true
				}
				wasBound := slot.boundA
				oldAddr := slot.addrA
				slot.addrA = fromAP
				slot.udpA = net.UDPAddrFromAddrPort(fromAP)
				slot.boundA = true
				slot.lastNonceA = nonce
				slot.hasLastNonceA = true
				if !wasBound || oldAddr != fromAP {
					slot.bindSeqA++
				}
			} else {
				if slot.boundB && fromAP != slot.addrB &&
					(matchedPC.sideBindSeq != slot.bindSeqB || matchedPC.sideDataSeq != slot.dataSeqB.Load()) {
					slot.mu.Unlock()
					return true
				}
				wasBound := slot.boundB
				oldAddr := slot.addrB
				slot.addrB = fromAP
				slot.udpB = net.UDPAddrFromAddrPort(fromAP)
				slot.boundB = true
				slot.lastNonceB = nonce
				slot.hasLastNonceB = true
				if !wasBound || oldAddr != fromAP {
					slot.bindSeqB++
				}
			}
		} else {
			// If our previous BindAck was dropped in transit, the peer retries
			// BindAnswer with the same nonce from its already-bound address.
			// Resend the 9-byte BindAck (zero amplification) so Binder.Bind
			// does not stall until BindLifetime.
			if (slot.boundA && fromAP == slot.addrA && slot.hasLastNonceA && subtle.ConstantTimeCompare(slot.lastNonceA[:], nonce[:]) == 1) ||
				(slot.boundB && fromAP == slot.addrB && slot.hasLastNonceB && subtle.ConstantTimeCompare(slot.lastNonceB[:], nonce[:]) == 1) {
				resend = true
			}
		}
		slot.mu.Unlock()
		if !matched && !resend {
			return true
		}
		slot.lastActivity.Store(now.UnixNano())
		if ack := link.EncodeGeneveBindAck(vni); ack != nil {
			_, _ = writeTo(ack, from)
		}
		return true

	case link.GeneveUnbind:
		tok, ok := link.DecodeGeneveUnbind(payload)
		if !ok {
			return true
		}
		slot.mu.RLock()
		allowA := (!slot.boundA || fromAP == slot.addrA) && subtle.ConstantTimeCompare([]byte(tok), []byte(slot.tokenA)) == 1
		allowB := (!slot.boundB || fromAP == slot.addrB) && subtle.ConstantTimeCompare([]byte(tok), []byte(slot.tokenB)) == 1
		slot.mu.RUnlock()
		if allowA || allowB {
			t.remove(vni)
		}
		return true
	}
	return false
}

// forward is the hot path on relay node R for GeneveProtoQUIC datagrams.
// It verifies that vni is an armed slot, that from matches a bound peer
// (anti-amplification), and that the partner is bound; if so, it forwards
// rawPkt in place without modifying the 8-byte Geneve header.
//
// Returns true if vni matched an R slot (whether forwarded or dropped), and
// false if vni is not owned by R's relayTable (so B can deliver it locally).
func (t *relayTable) forward(vni uint32, from net.Addr, rawPkt []byte, writeTo func([]byte, net.Addr) (int, error)) bool {
	t.mu.RLock()
	slot := t.slots[vni]
	t.mu.RUnlock()
	if slot == nil {
		return false
	}
	fromAP, ok := geneve.UDPAddrPort(from)
	if !ok {
		return true
	}
	var dst *net.UDPAddr
	slot.mu.RLock()
	switch {
	case slot.boundA && fromAP == slot.addrA:
		slot.dataSeqA.Add(1)
		if slot.boundB {
			dst = slot.udpB
		}
	case slot.boundB && fromAP == slot.addrB:
		slot.dataSeqB.Add(1)
		if slot.boundA {
			dst = slot.udpA
		}
	}
	slot.mu.RUnlock()
	if dst == nil {
		return true
	}
	slot.lastActivity.Store(time.Now().UnixNano())
	_, _ = writeTo(rawPkt, dst)
	return true
}

// bindRelay runs target node B's side of a Geneve peer relay: it races R's
// candidates with the 3-way anti-amplification Bind handshake (waitAck=true)
// so R records B's live UDP AddrPort and forwards A's end-to-end tunn-direct/3
// QUIC packets straight to B's virtual geneve.PacketConn / relayTr.
func (l *Listener) bindRelay(ctrl link.RelayControl) {
	l.bindRelayCtx(context.Background(), ctrl)
}

// bindRelayCtx is bindRelay with a parent context that aborts the in-flight
// bind (used by HandleRelay to cancel target-role binds whose RelayControlResp
// could not be written to the relay).
func (l *Listener) bindRelayCtx(parent context.Context, ctrl link.RelayControl) {
	if ctrl.VNI == 0 || ctrl.VNI > link.GeneveMaxVNI || ctrl.Token == "" || l.geneveBinder == nil {
		return
	}
	cands := usableCandidates(ctrl.RelayCands)
	if len(cands) == 0 {
		return
	}
	timeout := relayBindTimeout
	if ctrl.BindLifetimeMs > 0 {
		timeout = time.Duration(ctrl.BindLifetimeMs) * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	// Cancel in-flight binds promptly on listener shutdown.
	stopClosed := make(chan struct{})
	defer close(stopClosed)
	go func() {
		select {
		case <-l.closed:
			cancel()
		case <-stopClosed:
		}
	}()

	// Launch native IPv6 / already-routable relay binds immediately without
	// blocking on an uncached ipv4only.arpa NAT64 probe.
	rawCands := cands
	initialCands := rawCands
	needAsyncNAT64 := false
	if pfx, ok := netiface.NAT64Cached(); ok {
		initialCands = cand.SynthesizeNAT64WithPrefix(rawCands, pfx)
	} else if cand.HasPublicIPv4(rawCands) && !netiface.HasIPv4Route() {
		needAsyncNAT64 = true
	}
	initialCands = cand.FilterRoutableLocal(initialCands)
	if len(initialCands) == 0 && !needAsyncNAT64 {
		return
	}

	win := make(chan struct{}, 1)
	var (
		wg       sync.WaitGroup
		seenMu   sync.Mutex
		seenAddr = make(map[string]struct{}, len(initialCands))
	)
	launchCands := func(list []link.Candidate) {
		for _, c := range list {
			addr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
			if err != nil {
				continue
			}
			k := addr.String()
			seenMu.Lock()
			if _, dup := seenAddr[k]; dup {
				seenMu.Unlock()
				continue
			}
			seenAddr[k] = struct{}{}
			seenMu.Unlock()
			wg.Add(1)
			go func(addr *net.UDPAddr) {
				defer wg.Done()
				if err := l.geneveBinder.Bind(ctx, addr, ctrl.VNI, ctrl.Token, true); err == nil {
					select {
					case win <- struct{}{}:
						if ap, ok := geneve.UDPAddrPort(addr); ok {
							l.targetBinds.put(geneve.NewAddr(ap, ctrl.VNI), ctrl.Token)
						}
					default:
					}
				}
			}(addr)
		}
	}
	launchCands(initialCands)
	if needAsyncNAT64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pfx, ok := netiface.NAT64(ctx)
			if !ok || ctx.Err() != nil {
				return
			}
			launchCands(cand.FilterRoutableLocal(cand.SynthesizeNAT64WithPrefix(rawCands, pfx)))
		}()
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-win:
		cancel()
	case <-done:
	case <-ctx.Done():
	}
	<-done
}

const (
	maxTargetBinds = 1024
	targetBindTTL  = 10 * time.Minute
)

type targetBindEntry struct {
	token     string
	createdAt time.Time
}

// targetBindTable remembers the bind token for target-role Geneve bindings so
// handleQUIC can send a best-effort GeneveUnbind when the relayed QUIC
// connection closes.
type targetBindTable struct {
	mu sync.Mutex
	m  map[geneve.Addr]targetBindEntry
}

func (t *targetBindTable) put(addr geneve.Addr, token string) {
	if token == "" || addr.VNI == 0 || !addr.Relay.IsValid() {
		return
	}
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = make(map[geneve.Addr]targetBindEntry)
	}
	if len(t.m) >= maxTargetBinds {
		for k, v := range t.m {
			if now.Sub(v.createdAt) >= targetBindTTL {
				delete(t.m, k)
			}
		}
		if len(t.m) >= maxTargetBinds {
			var oldestKey geneve.Addr
			var oldestAt time.Time
			first := true
			for k, v := range t.m {
				if first || v.createdAt.Before(oldestAt) {
					oldestKey = k
					oldestAt = v.createdAt
					first = false
				}
			}
			if !first {
				delete(t.m, oldestKey)
			}
		}
	}
	t.m[addr] = targetBindEntry{token: token, createdAt: now}
}

func (t *targetBindTable) take(addr geneve.Addr) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	e, ok := t.m[addr]
	if !ok {
		return "", false
	}
	delete(t.m, addr)
	return e.token, true
}

func (l *Listener) unbindTargetConn(remote net.Addr) {
	if l == nil || l.geneveBinder == nil || remote == nil {
		return
	}
	var ga geneve.Addr
	switch a := remote.(type) {
	case geneve.Addr:
		ga = a
	case *geneve.Addr:
		if a == nil {
			return
		}
		ga = *a
	default:
		return
	}
	ga = geneve.NewAddr(ga.Relay, ga.VNI)
	if tok, ok := l.targetBinds.take(ga); ok {
		l.geneveBinder.Unbind(ga.RelayUDPAddr(), ga.VNI, tok)
	}
}
