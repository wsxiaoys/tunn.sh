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
// their callers by ID.
type relaySignalMux struct {
	sess   *ssh.Session
	stdin  io.WriteCloser
	stdout *bufio.Reader
	errb   *syncBuffer

	mu      sync.Mutex
	nextID  uint64
	pending map[uint64]chan signalResult
	dead    error

	writeMu  sync.Mutex
	closeOne sync.Once
}

// signalResult is one response (or the mux's death) delivered to a caller.
type signalResult struct {
	resp proto.SignalResp
	err  error
}

// newRelaySignalMux opens the `signal` session on cl. A relay that rejects the
// exec (an ssh request failure) returns an error, which the caller records as
// "this relay does not support signal".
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
		pending: map[uint64]chan signalResult{},
	}
	go m.readLoop()
	return m, nil
}

// do issues one signaling op over the mux and waits for its response.
//
// parentCtx is the caller's context and opCtx is the per-op timeout derived
// from parentCtx. If parentCtx ends (whether Canceled or DeadlineExceeded, e.g.
// probeUpgrade's short upgradeWindow), do returns errSessionAbandoned and
// removes its pending entry without touching the shared mux or connection. Only
// when opCtx expires while parentCtx is still live does do close the mux and
// report errRelayConnStalled so withRelay retires the stalled connection and
// retries once on a fresh dial.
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

func (m *relaySignalMux) do(parentCtx, opCtx context.Context, op, target string, payload any) (proto.SignalResp, error) {
	if err := parentCtx.Err(); err != nil {
		return proto.SignalResp{}, fmt.Errorf("%w: %w", errSessionAbandoned, err)
	}
	if err := opCtx.Err(); err != nil {
		return proto.SignalResp{}, fmt.Errorf("%w: %w", errRelayConnStalled, err)
	}
	raw, err := signalPayload(payload)
	if err != nil {
		return proto.SignalResp{}, err
	}
	ch := make(chan signalResult, 1)
	m.mu.Lock()
	if m.dead != nil {
		err := m.dead
		m.mu.Unlock()
		return proto.SignalResp{}, err
	}
	m.nextID++
	id := m.nextID
	m.pending[id] = ch
	m.mu.Unlock()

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
			m.remove(id)
			if perr := parentCtx.Err(); perr != nil {
				return proto.SignalResp{}, fmt.Errorf("%w: %w", errSessionAbandoned, perr)
			}
			if oerr := opCtx.Err(); oerr != nil {
				serr := fmt.Errorf("%w: %w", errRelayConnStalled, oerr)
				m.stall(serr)
				return proto.SignalResp{}, serr
			}
			m.mu.Lock()
			derr := m.dead
			m.mu.Unlock()
			if derr != nil {
				return proto.SignalResp{}, derr
			}
			return proto.SignalResp{}, err
		}
	case <-opCtx.Done():
		m.remove(id)
		if perr := parentCtx.Err(); perr != nil {
			return proto.SignalResp{}, fmt.Errorf("%w: %w", errSessionAbandoned, perr)
		}
		serr := fmt.Errorf("%w: %w", errRelayConnStalled, opCtx.Err())
		m.stall(serr)
		return proto.SignalResp{}, serr
	}

	select {
	case r := <-ch:
		if r.err != nil {
			return proto.SignalResp{}, r.err
		}
		if r.resp.Error == proto.SignalUnavailable {
			return proto.SignalResp{}, errors.New(proto.SignalUnavailable)
		}
		return r.resp, nil
	case <-opCtx.Done():
		m.remove(id)
		if perr := parentCtx.Err(); perr != nil {
			return proto.SignalResp{}, fmt.Errorf("%w: %w", errSessionAbandoned, perr)
		}
		serr := fmt.Errorf("%w: %w", errRelayConnStalled, opCtx.Err())
		m.stall(serr)
		return proto.SignalResp{}, serr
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

// dispatch delivers one response to its caller.
func (m *relaySignalMux) dispatch(resp proto.SignalResp) {
	m.mu.Lock()
	ch, ok := m.pending[resp.ID]
	if ok {
		delete(m.pending, resp.ID)
	}
	m.mu.Unlock()
	if ok {
		ch <- signalResult{resp: resp}
	}
}

// fail records the mux's death and fails every in-flight request.
func (m *relaySignalMux) fail(err error) {
	m.mu.Lock()
	if m.dead == nil {
		m.dead = err
	}
	pend := m.pending
	m.pending = map[uint64]chan signalResult{}
	m.mu.Unlock()
	for _, ch := range pend {
		ch <- signalResult{err: err}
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
