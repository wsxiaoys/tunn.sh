package geneve

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"time"
	"tunn.sh/internal/x/link"
)

const (
	bindInitialBackoff    = 25 * time.Millisecond
	bindMaxBackoff        = 400 * time.Millisecond
	bgAnswerMaxRetries    = 5
	phase2ReqRefreshEvery = 3
)

type bindKey struct {
	vni   uint32
	relay netip.AddrPort
}

type bindAttempt struct {
	vni       uint32
	relayAddr *net.UDPAddr
	token     string

	ready      chan struct{}
	readyOnce  sync.Once
	acked      chan struct{}
	ackedOnce  sync.Once
	cancel     chan struct{}
	cancelOnce sync.Once

	mu       sync.Mutex
	hasNonce bool
	nonce    [link.GeneveNonceLen]byte
}

func (a *bindAttempt) setNonce(n [link.GeneveNonceLen]byte) {
	a.mu.Lock()
	a.nonce = n
	a.hasNonce = true
	a.mu.Unlock()
}

func (a *bindAttempt) getNonce() ([link.GeneveNonceLen]byte, bool) {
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

func (a *bindAttempt) stop() {
	a.cancelOnce.Do(func() { close(a.cancel) })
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
	if b == nil || len(payload) == 0 || vni == 0 || vni > link.GeneveMaxVNI {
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
	case link.GeneveBindChallenge:
		nonce, ok := link.DecodeGeneveBindChallenge(payload)
		if !ok {
			return
		}
		select {
		case <-att.cancel:
			return
		case <-att.acked:
			return
		default:
		}
		att.setNonce(nonce)
		if ans := link.EncodeGeneveBindAnswer(vni, nonce, att.token); ans != nil {
			_, _ = b.writeTo(ans, from)
		}
		att.markReady()
	case link.GeneveBindAck:
		if !link.IsGeneveBindAck(payload) {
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
	_, err := b.BindCancel(ctx, relayAddr, vni, token, waitAck)
	return err
}

// BindCancel runs the 3-way Geneve bind like Bind and, on success, returns an
// idempotent cancel function that stops any background BindAnswer retries and
// removes the attempt from the binder.
func (b *Binder) BindCancel(ctx context.Context, relayAddr *net.UDPAddr, vni uint32, token string, waitAck bool) (func(), error) {
	if b == nil {
		return nil, errors.New("geneve: nil binder")
	}
	ap, ok := UDPAddrPort(relayAddr)
	if !ok {
		return nil, errors.New("geneve: invalid relay address")
	}
	reqPkt := link.EncodeGeneveBindReq(vni, token)
	if reqPkt == nil {
		return nil, errors.New("geneve: invalid vni or token")
	}
	target := net.UDPAddrFromAddrPort(ap)
	key := bindKey{vni: vni, relay: ap}
	att := &bindAttempt{
		vni:       vni,
		relayAddr: target,
		token:     token,
		ready:     make(chan struct{}),
		acked:     make(chan struct{}),
		cancel:    make(chan struct{}),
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
	cancelFn := func() {
		att.stop()
		cleanup()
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
			cancelFn()
			return nil, ctx.Err()
		case <-b.closed:
			cancelFn()
			return nil, net.ErrClosed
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
			cancelFn()
			return cancelFn, nil
		default:
		}
		// Return immediately so caller A can pipeline QUIC ClientHello behind
		// BindAnswer, while retrying BindAnswer briefly in the background in
		// case the first BindAnswer datagram was lost. Do not bind this retry
		// to the Bind call's ctx (which may be cancelled right after Bind
		// returns); callers stop it early via cancelFn, and it is strictly
		// bounded by bgAnswerMaxRetries, att.acked, att.cancel, and b.closed.
		go b.retryAnswerBG(att, cleanup)
		return cancelFn, nil
	}

	// Phase 2 (waitAck == true): wait for BindAck, retrying BindAnswer on
	// backoff and periodically re-sending BindReq in case R expired, evicted,
	// or rejected the previous challenge (for example, an in-flight packet from
	// the old address bumped dataSeq during a roam re-bind).
	defer cancelFn()
	backoff = bindInitialBackoff
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(backoff)

	retries := 0
	for {
		select {
		case <-att.acked:
			return cancelFn, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-b.closed:
			return nil, net.ErrClosed
		case <-timer.C:
			retries++
			if retries%phase2ReqRefreshEvery == 0 {
				_, _ = b.writeTo(reqPkt, target)
			} else if nonce, ok := att.getNonce(); ok {
				if ans := link.EncodeGeneveBindAnswer(vni, nonce, att.token); ans != nil {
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
		case <-att.cancel:
			return
		case <-b.closed:
			return
		case <-timer.C:
			select {
			case <-att.cancel:
				return
			default:
			}
			if nonce, ok := att.getNonce(); ok {
				if ans := link.EncodeGeneveBindAnswer(att.vni, nonce, att.token); ans != nil {
					_, _ = b.writeTo(ans, att.relayAddr)
				}
			}
			backoff = min(backoff*2, bindMaxBackoff)
			timer.Reset(backoff)
		}
	}
}

// Unbind sends a best-effort GeneveUnbind control datagram to relayAddr so the
// relay immediately releases its VNI forwarding slot instead of waiting for
// steady-state idle expiry.
func (b *Binder) Unbind(relayAddr *net.UDPAddr, vni uint32, token string) {
	if b == nil || relayAddr == nil {
		return
	}
	if pkt := link.EncodeGeneveUnbind(vni, token); pkt != nil {
		_, _ = b.writeTo(pkt, relayAddr)
	}
}
