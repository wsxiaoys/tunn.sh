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

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
)

// ── multiplexed signal stream on a pooled connection ────────────────────────

// relaySignalMux is one live `signal` session on a pooled relay connection. It
// writes SignalReq lines and routes the out-of-order SignalResp lines back to
// their callers by ID, supporting both single-response and multi-frame
// streaming (More: true ... More: false) operations.
type relaySignalMux struct {
	sess   *ssh.Session
	stdin  io.WriteCloser
	stdout *bufio.Reader
	errb   *syncBuffer

	mu      sync.Mutex
	nextID  uint64
	pending map[uint64]*signalWaiter
	dead    error

	writeMu  sync.Mutex
	closeOne sync.Once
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

// newRelaySignalMux opens the `signal` session on cl.
func newRelaySignalMux(cl *ssh.Client) (*relaySignalMux, error) {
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
	errb := &syncBuffer{}
	sess.Stderr = errb
	if err := sess.Start("signal"); err != nil {
		_ = sess.Close()
		return nil, err
	}
	m := &relaySignalMux{
		sess:    sess,
		stdin:   stdin,
		stdout:  bufio.NewReader(stdout),
		errb:    errb,
		pending: map[uint64]*signalWaiter{},
	}
	go m.readLoop()
	return m, nil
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
// from parentCtx. If parentCtx ends (whether Canceled or DeadlineExceeded, e.g.
// probeUpgrade's short upgradeWindow), doStream returns errSessionAbandoned and
// removes its pending entry without touching the shared mux or connection. Only
// when opCtx expires while parentCtx is still live does doStream close the mux
// and report errRelayConnStalled so withRelay retires the stalled connection
// and retries once on a fresh dial.
func (m *relaySignalMux) doStream(parentCtx, opCtx context.Context, op, target string, payload any, onResp func(proto.SignalResp) bool) error {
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
	m.nextID++
	id := m.nextID
	m.pending[id] = w
	m.mu.Unlock()
	defer func() {
		m.remove(id)
		w.close()
	}()

	req := proto.SignalReq{ID: id, Op: op, Target: target, Payload: raw}
	writeDone := make(chan error, 1)
	go func() {
		m.writeMu.Lock()
		defer m.writeMu.Unlock()
		if opCtx.Err() != nil {
			writeDone <- opCtx.Err()
			return
		}
		writeDone <- proto.WriteSignalReq(m.stdin, req)
	}()
	select {
	case err = <-writeDone:
		if err != nil {
			if perr := parentCtx.Err(); perr != nil {
				return fmt.Errorf("%w: %w", errSessionAbandoned, perr)
			}
			if oerr := opCtx.Err(); oerr != nil {
				serr := fmt.Errorf("%w: %w", errRelayConnStalled, oerr)
				m.stall(serr)
				return serr
			}
			m.mu.Lock()
			derr := m.dead
			m.mu.Unlock()
			if derr != nil {
				return derr
			}
			return err
		}
	case <-opCtx.Done():
		if perr := parentCtx.Err(); perr != nil {
			return fmt.Errorf("%w: %w", errSessionAbandoned, perr)
		}
		serr := fmt.Errorf("%w: %w", errRelayConnStalled, opCtx.Err())
		m.stall(serr)
		return serr
	}

	for {
		for {
			resp, ok, derr := w.pop()
			if ok {
				if resp.Error == proto.SignalUnavailable {
					return errors.New(proto.SignalUnavailable)
				}
				keepGoing := true
				if onResp != nil {
					keepGoing = onResp(resp)
				}
				if !resp.More || !keepGoing {
					return nil
				}
				continue
			}
			if derr != nil {
				return derr
			}
			break
		}
		select {
		case <-w.notify:
		case <-opCtx.Done():
			if perr := parentCtx.Err(); perr != nil {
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
			m.fail(fmt.Errorf("signal: upstream ended: %w", err))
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
	w, ok := m.pending[resp.ID]
	if ok && !resp.More {
		delete(m.pending, resp.ID)
	}
	m.mu.Unlock()
	if ok {
		w.deliver(resp)
	}
}

// fail records the mux's death and fails every in-flight request.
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
}

// stall records a stalled-mux error for every pending and future caller before
// closing the underlying session, so concurrent waiters see errRelayConnStalled
// (retiring rc) instead of a readLoop EOF (which would drop rc and kill active
// streams sharing it).
func (m *relaySignalMux) stall(err error) {
	m.fail(err)
	m.close()
}

// close tears down the session once.
func (m *relaySignalMux) close() {
	m.closeOne.Do(func() {
		// Close the SSH session channel directly instead of calling
		// m.stdin.Close(): sessionStdin.Close mutates ssh.channel.sentEOF
		// without synchronization against concurrent WriteSignalReq, and taking
		// writeMu here could deadlock if a write is stalled on SSH flow control
		// (remoteWin only unblocks once rc.client.Close() runs after m.close()).
		if m.sess != nil {
			_ = m.sess.Close()
		}
	})
}
