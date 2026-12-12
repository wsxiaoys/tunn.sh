package geneve

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"time"

	"tunn.sh/internal/proto"
)

const (
	bindInitialBackoff = 25 * time.Millisecond
	bindMaxBackoff     = 400 * time.Millisecond
	bgAnswerMaxRetries = 5
)

type bindKey struct {
	vni   uint32
	relay netip.AddrPort
}

type bindAttempt struct {
	vni       uint32
	relayAddr *net.UDPAddr

	ready     chan struct{}
	readyOnce sync.Once
	acked     chan struct{}
	ackedOnce sync.Once

	mu       sync.Mutex
	hasNonce bool
	nonce    [proto.GeneveNonceLen]byte
}

func (a *bindAttempt) setNonce(n [proto.GeneveNonceLen]byte) {
	a.mu.Lock()
	a.nonce = n
	a.hasNonce = true
	a.mu.Unlock()
}

func (a *bindAttempt) getNonce() ([proto.GeneveNonceLen]byte, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.nonce, a.hasNonce
}

func (a *bindAttempt) markReady() {
	a.readyOnce.Do(func() { close(a.ready) })
}

func (a *bindAttempt) markAcked() {
	a.ackedOnce.Do(func() { close(a.acked) })
	a.markReady()
}

// Binder drives the 3-way anti-amplification Geneve Bind handshake
// (BindReq → BindChallenge → BindAnswer → BindAck) on behalf of both caller A
// and target B.
type Binder struct {
	writeTo func([]byte, net.Addr) (int, error)
	closed  <-chan struct{}

	mu       sync.Mutex
	attempts map[bindKey]*bindAttempt
}

// NewBinder creates a Binder that writes control packets via writeTo and stops
// background retries when closed is closed.
func NewBinder(writeTo func([]byte, net.Addr) (int, error), closed <-chan struct{}) *Binder {
	return &Binder{
		writeTo:  writeTo,
		closed:   closed,
		attempts: make(map[bindKey]*bindAttempt),
	}
}

// HandleControl processes an incoming GeneveProtoControl payload (the bytes
// after the 8-byte Geneve header) from a relay R.
//
// On BindChallenge it immediately replies with BindAnswer and wakes any caller
// waiting in Bind. On BindAck it marks the bind confirmed so retries stop.
func (b *Binder) HandleControl(vni uint32, from net.Addr, payload []byte) {
	if b == nil || len(payload) == 0 || vni == 0 || vni > proto.GeneveMaxVNI {
		return
	}
	ap, ok := UDPAddrPort(from)
	if !ok {
		return
	}
	key := bindKey{vni: vni, relay: ap}
	b.mu.Lock()
	att := b.attempts[key]
	b.mu.Unlock()
	if att == nil {
		return
	}

	switch payload[0] {
	case proto.GeneveBindChallenge:
		nonce, ok := proto.DecodeGeneveBindChallenge(payload)
		if !ok {
			return
		}
		att.setNonce(nonce)
		if ans := proto.EncodeGeneveBindAnswer(vni, nonce); ans != nil {
			_, _ = b.writeTo(ans, from)
		}
		att.markReady()
	case proto.GeneveBindAck:
		if !proto.IsGeneveBindAck(payload) {
			return
		}
		att.markAcked()
	}
}

// Bind runs the 3-way Geneve bind against relayAddr for (vni, token).
//
// When waitAck is false (active caller A), Bind returns as soon as
// BindChallenge is received and BindAnswer is sent, allowing A to pipeline its
// QUIC ClientHello immediately behind BindAnswer while a brief bounded
// background goroutine retries BindAnswer if BindAck has not yet arrived.
//
// When waitAck is true (passive target B), Bind waits until R confirms the
// binding with BindAck, retrying BindReq and BindAnswer with short backoff.
func (b *Binder) Bind(ctx context.Context, relayAddr *net.UDPAddr, vni uint32, token string, waitAck bool) error {
	if b == nil {
		return errors.New("geneve: nil binder")
	}
	ap, ok := UDPAddrPort(relayAddr)
	if !ok {
		return errors.New("geneve: invalid relay address")
	}
	reqPkt := proto.EncodeGeneveBindReq(vni, token)
	if reqPkt == nil {
		return errors.New("geneve: invalid vni or token")
	}
	target := net.UDPAddrFromAddrPort(ap)
	key := bindKey{vni: vni, relay: ap}
	att := &bindAttempt{
		vni:       vni,
		relayAddr: target,
		ready:     make(chan struct{}),
		acked:     make(chan struct{}),
	}

	b.mu.Lock()
	b.attempts[key] = att
	b.mu.Unlock()

	cleanup := func() {
		b.mu.Lock()
		if b.attempts[key] == att {
			delete(b.attempts, key)
		}
		b.mu.Unlock()
	}

	// Phase 1: send BindReq with short backoff until BindChallenge is answered.
	backoff := bindInitialBackoff
	_, _ = b.writeTo(reqPkt, target)
	timer := time.NewTimer(backoff)
	defer timer.Stop()

phase1:
	for {
		select {
		case <-att.ready:
			break phase1
		case <-ctx.Done():
			cleanup()
			return ctx.Err()
		case <-b.closed:
			cleanup()
			return net.ErrClosed
		case <-timer.C:
			_, _ = b.writeTo(reqPkt, target)
			backoff = min(backoff*2, bindMaxBackoff)
			timer.Reset(backoff)
		}
	}

	if !waitAck {
		// Check if BindAck already arrived.
		select {
		case <-att.acked:
			cleanup()
			return nil
		default:
		}
		// Return immediately so caller A can pipeline QUIC ClientHello behind
		// BindAnswer, while retrying BindAnswer briefly in the background in
		// case the first BindAnswer datagram was lost. Do not bind this retry
		// to the Bind call's ctx (which may be cancelled right after Bind
		// returns); it is strictly bounded by bgAnswerMaxRetries, att.acked,
		// and b.closed.
		go b.retryAnswerBG(att, cleanup)
		return nil
	}

	// Phase 2 (waitAck == true): wait for BindAck, retrying BindAnswer on backoff.
	defer cleanup()
	backoff = bindInitialBackoff
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(backoff)

	for {
		select {
		case <-att.acked:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-b.closed:
			return net.ErrClosed
		case <-timer.C:
			if nonce, ok := att.getNonce(); ok {
				if ans := proto.EncodeGeneveBindAnswer(vni, nonce); ans != nil {
					_, _ = b.writeTo(ans, target)
				}
			} else {
				_, _ = b.writeTo(reqPkt, target)
			}
			backoff = min(backoff*2, bindMaxBackoff)
			timer.Reset(backoff)
		}
	}
}

func (b *Binder) retryAnswerBG(att *bindAttempt, cleanup func()) {
	defer cleanup()
	backoff := 50 * time.Millisecond
	timer := time.NewTimer(backoff)
	defer timer.Stop()
	for i := 0; i < bgAnswerMaxRetries; i++ {
		select {
		case <-att.acked:
			return
		case <-b.closed:
			return
		case <-timer.C:
			if nonce, ok := att.getNonce(); ok {
				if ans := proto.EncodeGeneveBindAnswer(att.vni, nonce); ans != nil {
					_, _ = b.writeTo(ans, att.relayAddr)
				}
			}
			backoff = min(backoff*2, bindMaxBackoff)
			timer.Reset(backoff)
		}
	}
}
