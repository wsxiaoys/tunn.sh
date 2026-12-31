package relayssh

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
)

// ── multiplexed signal stream on a pooled connection ────────────────────────

// signalPingCall coalesces concurrent SignalOpPing liveness probes on one
// relaySignalMux.
type signalPingCall struct {
	done chan struct{}
	err  error
}

// relaySignalMux is one live `signal` session on a pooled relay connection. It
// writes SignalReq lines and routes the out-of-order SignalResp lines back to
// their callers by ID, supporting both single-response and multi-frame
// streaming (More: true ... More: false) operations, bounded SignalOpPing
// liveness probing, and best-effort SignalOpCancel forwarding.
type relaySignalMux struct {
	sess              *ssh.Session
	stdin             io.WriteCloser
	stdout            *bufio.Reader
	pingThreshold     time.Duration
	idlePingThreshold time.Duration
	pingTimeout       time.Duration
	nowFn             func() time.Time
	onStall           func()
	onDead            func(*relaySignalMux)

	mu       sync.Mutex
	nextID   uint64
	pending  map[uint64]*signalWaiter
	dead     error
	lastRecv time.Time
	pinging  *signalPingCall

	writeMu    sync.Mutex
	closeOne   sync.Once
	retireOnce sync.Once
	deadOnce   sync.Once
	startOnce  sync.Once
}

func (m *relaySignalMux) clockNow() time.Time {
	if m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now()
}

// signalWaiter decouples readLoop from caller consumption so a slow, stopped,
// or canceled streaming caller can never block dispatch for sibling RPCs on
// the shared mux.
type signalWaiter struct {
	mu     sync.Mutex
	queue  []proto.SignalResp
	err    error
	closed bool
	notify chan struct{}
}

func newSignalWaiter() *signalWaiter {
	return &signalWaiter{notify: make(chan struct{}, 1)}
}

func (w *signalWaiter) deliver(resp proto.SignalResp) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.queue = append(w.queue, resp)
	w.mu.Unlock()
	select {
	case w.notify <- struct{}{}:
	default:
	}
}

func (w *signalWaiter) fail(err error) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	if w.err == nil {
		w.err = err
	}
	w.mu.Unlock()
	select {
	case w.notify <- struct{}{}:
	default:
	}
}

func (w *signalWaiter) close() {
	w.mu.Lock()
	w.closed = true
	w.queue = nil
	w.mu.Unlock()
}

func (w *signalWaiter) pop() (proto.SignalResp, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.queue) > 0 {
		resp := w.queue[0]
		w.queue[0] = proto.SignalResp{}
		w.queue = w.queue[1:]
		if len(w.queue) == 0 {
			w.queue = nil
		}
		return resp, true, nil
	}
	return proto.SignalResp{}, false, w.err
}

// newRelaySignalMux opens the `signal` session on cl. The caller must invoke
// start() after binding the mux to its owning relayConn so readLoop's onDead
// callback cannot race ahead of binding.
func newRelaySignalMux(cl *ssh.Client, pool *RelayPool, onStall func(), onDead func(*relaySignalMux)) (*relaySignalMux, error) {
	if cl == nil {
		return nil, net.ErrClosed
	}
	sess, err := cl.NewSession()
	if err != nil {
		return nil, err
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		_ = sess.Close()
		return nil, err
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		_ = sess.Close()
		return nil, err
	}
	if err := sess.Start("signal"); err != nil {
		_ = sess.Close()
		return nil, err
	}
	nowFn := time.Now
	if pool != nil {
		nowFn = pool.clockNow
	}
	m := &relaySignalMux{
		sess:              sess,
		stdin:             stdin,
		stdout:            bufio.NewReader(stdout),
		pingThreshold:     pool.effectiveSignalPingThreshold(),
		idlePingThreshold: pool.effectiveSignalIdlePingThreshold(),
		pingTimeout:       pool.effectiveSignalPingTimeout(),
		nowFn:             nowFn,
		onStall:           onStall,
		onDead:            onDead,
		pending:           map[uint64]*signalWaiter{},
		lastRecv:          nowFn(),
	}
	return m, nil
}

func (m *relaySignalMux) start() {
	m.startOnce.Do(func() {
		go m.readLoop()
	})
}

// signalPayload marshals an op payload to raw JSON; a nil payload is empty.
func signalPayload(v any) (json.RawMessage, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// probeLiveness starts (or joins) a coalesced SignalOpPing probe on m. If the
// ping times out or fails, runPing calls m.stall(errRelayConnStalled) — which
// also invokes m.onStall() to retire the dead pooled relayConn promptly even
// if the initiating caller's parentCtx already expired.
func (m *relaySignalMux) probeLiveness() *signalPingCall {
	if m.pingThreshold <= 0 {
		return nil
	}
	m.mu.Lock()
	if m.dead != nil {
		m.mu.Unlock()
		return nil
	}
	if m.pinging != nil {
		call := m.pinging
		m.mu.Unlock()
		return call
	}
	call := &signalPingCall{done: make(chan struct{})}
	m.pinging = call
	m.nextID++
	id := m.nextID
	w := newSignalWaiter()
	m.pending[id] = w
	m.mu.Unlock()

	go m.runPing(call, id, w)
	return call
}

func (m *relaySignalMux) runPing(call *signalPingCall, id uint64, w *signalWaiter) {
	defer func() {
		m.mu.Lock()
		if m.pinging == call {
			m.pinging = nil
		}
		delete(m.pending, id)
		m.mu.Unlock()
		w.close()
		close(call.done)
	}()

	req := proto.SignalReq{ID: id, Op: proto.SignalOpPing}
	writeDone := make(chan error, 1)
	go func() {
		m.writeMu.Lock()
		defer m.writeMu.Unlock()
		m.mu.Lock()
		derr := m.dead
		m.mu.Unlock()
		if derr != nil {
			writeDone <- derr
			return
		}
		writeDone <- proto.WriteSignalReq(m.stdin, req)
	}()

	timer := time.NewTimer(m.pingTimeout)
	defer timer.Stop()

	select {
	case err := <-writeDone:
		if err != nil {
			m.mu.Lock()
			derr := m.dead
			m.mu.Unlock()
			if derr != nil {
				call.err = derr
				return
			}
			serr := fmt.Errorf("%w: signal ping write: %w", errRelayConnStalled, err)
			m.stall(serr)
			call.err = serr
			return
		}
	case <-timer.C:
		serr := fmt.Errorf("%w: signal ping write timeout", errRelayConnStalled)
		m.stall(serr)
		call.err = serr
		return
	}

	for {
		resp, ok, derr := w.pop()
		if ok {
			if !resp.OK {
				serr := fmt.Errorf("%w: signal ping failed: %s", errRelayConnStalled, resp.Error)
				m.stall(serr)
				call.err = serr
			}
			return
		}
		if derr != nil {
			call.err = derr
			return
		}
		select {
		case <-w.notify:
		case <-timer.C:
			serr := fmt.Errorf("%w: signal ping timeout", errRelayConnStalled)
			m.stall(serr)
			call.err = serr
			return
		}
	}
}

// sendCancel sends a best-effort SignalOpCancel frame for id without blocking
// indefinitely if the SSH channel is stalled on flow control.
func (m *relaySignalMux) sendCancel(id uint64) {
	m.sendCancelIf(id, nil)
}

// sendCancelIf sends a best-effort SignalOpCancel frame for id, optionally
// checking shouldSend while holding m.writeMu so a write-phase cancel emits
// SignalOpCancel iff the corresponding request was actually written to m.stdin.
func (m *relaySignalMux) sendCancelIf(id uint64, shouldSend func() bool) {
	if id == 0 {
		return
	}
	m.mu.Lock()
	dead := m.dead != nil
	m.mu.Unlock()
	if dead {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.writeMu.Lock()
		defer m.writeMu.Unlock()
		if shouldSend != nil && !shouldSend() {
			return
		}
		m.mu.Lock()
		isDead := m.dead != nil
		m.mu.Unlock()
		if isDead {
			return
		}
		_ = proto.WriteSignalReq(m.stdin, proto.SignalReq{ID: id, Op: proto.SignalOpCancel})
	}()
	select {
	case <-done:
	case <-time.After(50 * time.Millisecond):
	}
}

// do issues one single-response signaling op over the mux and waits for its
// terminal response.
func (m *relaySignalMux) do(parentCtx, opCtx context.Context, op, target string, payload any) (proto.SignalResp, error) {
	var last proto.SignalResp
	err := m.doStream(parentCtx, opCtx, op, target, payload, func(resp proto.SignalResp) bool {
		last = resp
		return true
	})
	if err != nil {
		return proto.SignalResp{}, err
	}
	return last, nil
}

// doStream issues one signaling op over the mux and invokes onResp for each
// SignalResp frame while resp.More is true, stopping cleanly on the terminal
// frame (More == false) or when onResp returns false.
//
// parentCtx is the caller's context and opCtx is the per-op timeout derived
// from parentCtx. While an RPC is in flight, doStream runs bounded
// SignalOpPing liveness probes (immediately when reusing a stream idle >
// idlePingThreshold, and after pingThreshold of silence) so a blackholed
// transport fails fast with errRelayConnStalled and retires the pooled
// connection instead of hanging for 25s or being misclassified as benign
// errSessionAbandoned under a tighter parentCtx. On client cancellation or
// early stop, doStream sends a best-effort SignalOpCancel for the request ID.
func (m *relaySignalMux) doStream(parentCtx, opCtx context.Context, op, target string, payload any, onResp func(proto.SignalResp) bool) error {
	m.mu.Lock()
	preDead := m.dead
	m.mu.Unlock()
	if preDead != nil {
		return preDead
	}
	if err := parentCtx.Err(); err != nil {
		return fmt.Errorf("%w: %w", errSessionAbandoned, err)
	}
	if err := opCtx.Err(); err != nil {
		return fmt.Errorf("%w: %w", errRelayConnStalled, err)
	}
	raw, err := signalPayload(payload)
	if err != nil {
		return err
	}
	w := newSignalWaiter()
	m.mu.Lock()
	if m.dead != nil {
		err := m.dead
		m.mu.Unlock()
		return err
	}
	needIdlePing := m.idlePingThreshold > 0 && !m.lastRecv.IsZero() && m.clockNow().Sub(m.lastRecv) > m.idlePingThreshold
	m.nextID++
	id := m.nextID
	m.pending[id] = w
	m.mu.Unlock()
	defer func() {
		m.remove(id)
		w.close()
	}()

	req := proto.SignalReq{ID: id, Op: op, Target: target, Payload: raw}
	var wrote atomic.Bool
	writeDone := make(chan error, 1)
	go func() {
		m.writeMu.Lock()
		defer m.writeMu.Unlock()
		if opCtx.Err() != nil {
			writeDone <- opCtx.Err()
			return
		}
		wrote.Store(true)
		writeDone <- proto.WriteSignalReq(m.stdin, req)
	}()
	select {
	case err = <-writeDone:
		if err != nil {
			m.mu.Lock()
			derr := m.dead
			m.mu.Unlock()
			if derr != nil {
				return derr
			}
			if perr := parentCtx.Err(); perr != nil {
				return fmt.Errorf("%w: %w", errSessionAbandoned, perr)
			}
			if oerr := opCtx.Err(); oerr != nil {
				serr := fmt.Errorf("%w: %w", errRelayConnStalled, oerr)
				m.stall(serr)
				return serr
			}
			werr := fmt.Errorf("%w: write: %w", errSignalMuxDead, err)
			m.fail(werr)
			return werr
		}
	case <-opCtx.Done():
		m.mu.Lock()
		derr := m.dead
		m.mu.Unlock()
		if derr != nil && errors.Is(derr, errRelayConnStalled) {
			return derr
		}
		m.sendCancelIf(id, wrote.Load)
		if perr := parentCtx.Err(); perr != nil {
			if errors.Is(perr, context.DeadlineExceeded) {
				m.probeLiveness()
			}
			return fmt.Errorf("%w: %w", errSessionAbandoned, perr)
		}
		serr := fmt.Errorf("%w: %w", errRelayConnStalled, opCtx.Err())
		m.stall(serr)
		return serr
	}

	if needIdlePing {
		m.probeLiveness()
	}

	loopDone := make(chan struct{})
	defer close(loopDone)
	pingDone := make(chan struct{}, 1)

	var (
		silenceTimer *time.Timer
		silenceC     <-chan time.Time
	)
	if m.pingThreshold > 0 {
		silenceTimer = time.NewTimer(m.pingThreshold)
		silenceC = silenceTimer.C
		defer silenceTimer.Stop()
	}
	resetSilence := func() {
		if silenceTimer == nil {
			return
		}
		if !silenceTimer.Stop() {
			select {
			case <-silenceTimer.C:
			default:
			}
		}
		silenceTimer.Reset(m.pingThreshold)
	}

	emitted := false
	for {
		for {
			resp, ok, derr := w.pop()
			if ok {
				if resp.Error == proto.SignalUnavailable {
					return errors.New(proto.SignalUnavailable)
				}
				emitted = true
				keepGoing := true
				if onResp != nil {
					keepGoing = onResp(resp)
				}
				if !resp.More {
					return nil
				}
				if !keepGoing {
					m.sendCancel(id)
					return nil
				}
				resetSilence()
				continue
			}
			if derr != nil {
				return derr
			}
			break
		}
		select {
		case <-w.notify:
		case <-silenceC:
			if call := m.probeLiveness(); call != nil {
				go func(c *signalPingCall) {
					select {
					case <-c.done:
						select {
						case pingDone <- struct{}{}:
						case <-loopDone:
						}
					case <-loopDone:
					}
				}(call)
			}
		case <-pingDone:
			resetSilence()
		case <-opCtx.Done():
			m.mu.Lock()
			derr := m.dead
			m.mu.Unlock()
			if derr != nil && errors.Is(derr, errRelayConnStalled) {
				return derr
			}
			m.sendCancel(id)
			if perr := parentCtx.Err(); perr != nil {
				if !emitted && errors.Is(perr, context.DeadlineExceeded) {
					m.probeLiveness()
				}
				return fmt.Errorf("%w: %w", errSessionAbandoned, perr)
			}
			serr := fmt.Errorf("%w: %w", errRelayConnStalled, opCtx.Err())
			m.stall(serr)
			return serr
		}
	}
}

// remove forgets a pending request.
func (m *relaySignalMux) remove(id uint64) {
	m.mu.Lock()
	delete(m.pending, id)
	m.mu.Unlock()
}

// readLoop routes upstream responses to their callers until the stream ends.
func (m *relaySignalMux) readLoop() {
	for {
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(m.stdout, &resp); err != nil {
			m.fail(fmt.Errorf("%w: signal: upstream ended: %w", errSignalMuxDead, err))
			return
		}
		m.dispatch(resp)
	}
}

// dispatch delivers one response frame to its caller. Intermediate frames
// (resp.More == true) leave pending[resp.ID] active until the terminal frame
// arrives or the caller cancels / stops early.
func (m *relaySignalMux) dispatch(resp proto.SignalResp) {
	m.mu.Lock()
	m.lastRecv = m.clockNow()
	w, ok := m.pending[resp.ID]
	if ok && !resp.More {
		delete(m.pending, resp.ID)
	}
	m.mu.Unlock()
	if ok {
		w.deliver(resp)
	}
}

// fail records the mux's death, fails every in-flight request, closes the
// dead signal session, and unbinds it from its owning relayConn.
func (m *relaySignalMux) fail(err error) {
	m.mu.Lock()
	if m.dead == nil {
		m.dead = err
	}
	pend := m.pending
	m.pending = map[uint64]*signalWaiter{}
	m.mu.Unlock()
	for _, w := range pend {
		w.fail(err)
	}
	m.close()
	if m.onDead != nil {
		m.deadOnce.Do(func() { m.onDead(m) })
	}
}

// stall records a stalled-mux error for every pending and future caller before
// closing the underlying session and retiring the owning pooled connection, so
// concurrent waiters see errRelayConnStalled (retiring rc) instead of a
// readLoop EOF (which would drop rc and kill active streams sharing it).
func (m *relaySignalMux) stall(err error) {
	m.fail(err)
	if m.onStall != nil {
		m.retireOnce.Do(m.onStall)
	}
}

// close tears down the session once asynchronously so callers (stall,
// relayConn.close, RelayPool.Reset/Close) never block on SSH_MSG_CHANNEL_CLOSE
// over a blackholed socket before rc.client.Close() or pool.retire(rc) runs.
func (m *relaySignalMux) close() {
	m.closeOne.Do(func() {
		// Close the SSH session channel directly instead of calling
		// m.stdin.Close(): sessionStdin.Close mutates ssh.channel.sentEOF
		// without synchronization against concurrent WriteSignalReq, and taking
		// writeMu here could deadlock if a write is stalled on SSH flow control
		// (remoteWin only unblocks once rc.client.Close() runs after m.close()).
		if m.sess != nil {
			sess := m.sess
			go func() { _ = sess.Close() }()
		}
	})
}
