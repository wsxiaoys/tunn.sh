package relayssh

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link/dial"
)

// ── punch ───────────────────────────────────────────────────────────────────

// StartPunch begins the punch signaling channel. It launches the pooled relay
// connection's setup in the background, so StartPunch returns before the TCP
// dial and SSH handshake finish and the caller can overlap that relay setup
// with its own local STUN gather (the RelayTransport contract); any setup
// failure — a dial error or a relay refusal — surfaces verbatim from the
// handle's Exchange. The exchange itself is issued over the connection's
// multiplexed `signal` stream, falling back to a single-shot `punch <target>`
// session on a relay that does not serve `signal`.
func (c *RelayClient) StartPunch(ctx context.Context) (dial.RelayPunch, error) {
	sctx, cancel := context.WithCancel(ctx)
	ap := &asyncPunch{cancel: cancel, ready: make(chan struct{})}
	go func() {
		_, err := c.connect(sctx)
		var p dial.RelayPunch
		if err == nil {
			p = &clientPunch{c: c, ctx: sctx}
		}
		ap.finish(p, err)
	}()
	return ap, nil
}

// errPunchClosed is returned by an asyncPunch handle used after it was closed:
// the caller abandoned the punch before its relay connection was ready.
var errPunchClosed = errors.New("tunn.sh: relay punch closed before use")

// asyncPunch is a punch channel whose relay setup (dial, handshake) runs in the
// background, so StartPunch can return before that setup finishes — the overlap
// the caller's STUN gather needs. Exchange waits for the setup to conclude and
// then delegates to the opened channel; Close abandons a setup still in flight
// without dropping the shared *ssh.Client.
type asyncPunch struct {
	cancel context.CancelFunc

	// ready is closed once the background setup has concluded (punch/err set).
	ready chan struct{}

	mu       sync.Mutex
	punch    dial.RelayPunch
	err      error
	closed   bool
	finished bool
}

// finish records the background setup's outcome and releases any Exchange
// waiting on it. When the handle was already closed while setup was still
// running, the channel it produced is closed here, so an abandoned StartPunch
// leaks no session.
func (a *asyncPunch) finish(p dial.RelayPunch, err error) {
	a.mu.Lock()
	a.punch, a.err, a.finished = p, err, true
	closeIt := a.closed && p != nil
	a.mu.Unlock()
	if closeIt {
		_ = p.Close()
	}
	close(a.ready)
}

func (a *asyncPunch) Exchange(req proto.PunchReq) (proto.PunchResp, error) {
	<-a.ready
	a.mu.Lock()
	p, err, closed := a.punch, a.err, a.closed
	a.mu.Unlock()
	if err != nil {
		return proto.PunchResp{}, err
	}
	if closed || p == nil {
		return proto.PunchResp{}, errPunchClosed
	}
	return p.Exchange(req)
}

func (a *asyncPunch) Close() error {
	// Cancel the child context so a setup still in flight stops promptly. The
	// shared *ssh.Client is kept: setup treats a caller cancellation as an
	// abandonment, not a dead connection (see errSessionAbandoned).
	a.cancel()
	a.mu.Lock()
	a.closed = true
	p, finished := a.punch, a.finished
	a.mu.Unlock()
	if finished {
		// The background setup already concluded: we own the channel.
		if p != nil {
			return p.Close()
		}
		return nil
	}
	// Still in flight: the background setup owns the channel and finish closes
	// it once its outcome is known.
	return nil
}

// clientPunch is a punch channel served by the shared relay connection. Its
// Exchange is issued lazily over the multiplexed `signal` stream, so the
// background setup only has to warm the connection.
type clientPunch struct {
	c   *RelayClient
	ctx context.Context
}

func (p *clientPunch) Exchange(req proto.PunchReq) (proto.PunchResp, error) {
	// Bound each attempt: a relay that accepts the op and then never answers (a
	// silent node or half-open TCP socket) must not pin the caller. Deriving
	// the op timeout inside signalOp gives a retry on a freshly dialed
	// connection its own budget while keeping caller p.ctx expiry distinct from
	// an op timeout.
	return withRelay(p.c, p.ctx, func(rc *relayConn) (proto.PunchResp, error) {
		timeout := dial.PunchTimeout
		if p.c.cfg.punchTimeout > 0 {
			timeout = p.c.cfg.punchTimeout
		}
		resp, err := p.c.signalOp(rc, p.ctx, timeout, proto.SignalOpPunch, p.c.cfg.Target, req)
		if err != nil {
			return proto.PunchResp{}, err
		}
		if !resp.OK {
			return proto.PunchResp{}, proto.NewSignalError(resp.Code, resp.Error)
		}
		var out proto.PunchResp
		if err := json.Unmarshal(resp.Payload, &out); err != nil {
			return out, err
		}
		return out, nil
	})
}

func (p *clientPunch) Close() error { return nil }
