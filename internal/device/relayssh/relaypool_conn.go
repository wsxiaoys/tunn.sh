package relayssh

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// errRelayConnStalled marks a relay connection whose setup or signaling RPC
// timed out (e.g. a half-open TCP socket after a network change). Unlike
// errSessionAbandoned (caller cancellation), this is treated as a dead
// connection so withRelay retires the poisoned entry and retries on a fresh dial.
var errRelayConnStalled = errors.New("tunn.sh: relay connection stalled")

// errSignalMuxDead marks a multiplexed `signal` session whose stream ended
// (EOF/write error) independently of healthy sibling streams sharing the pooled
// SSH connection. Callers must retire (activeRefs-aware) rather than hard-drop
// the owning relayConn so sibling DialRelay/RoomWatch streams survive.
var errSignalMuxDead = errors.New("tunn.sh: relay signal mux closed")

// muxCall tracks one in-flight newRelaySignalMux for a relayConn so concurrent
// callers coalesce without holding rc.mu across the network.
type muxCall struct {
	done chan struct{}
	mux  *relaySignalMux
	err  error
}

// relayConn is one pooled relay connection plus its lazily-opened signal mux.
type relayConn struct {
	pool      *RelayPool
	key       string
	client    *ssh.Client
	hostKey   string
	createdAt time.Time

	mu            sync.Mutex
	mux           *relaySignalMux
	muxOpening    *muxCall
	closed        bool
	lastUsed      time.Time
	activeRefs    int
	retired       bool
	keepAliveStop chan struct{}
	closeOnce     sync.Once
}

// touch marks the connection as recently used.
func (rc *relayConn) touch() {
	rc.mu.Lock()
	rc.lastUsed = rc.pool.clockNow()
	rc.mu.Unlock()
}

// acquire pins the connection as in use by an active long-lived stream
// (DialRelay, DialDiag, RoomWatch), so the idle reaper never closes it while
// the stream is live.
func (rc *relayConn) acquire() {
	rc.mu.Lock()
	rc.activeRefs++
	rc.lastUsed = rc.pool.clockNow()
	rc.mu.Unlock()
}

// release drops a pin from acquire and refreshes lastUsed so the idle window
// starts after the stream closes. If the connection was retired by Reset while
// active, dropping the last pin closes it cleanly.
func (rc *relayConn) release() {
	rc.mu.Lock()
	if rc.activeRefs > 0 {
		rc.activeRefs--
	}
	rc.lastUsed = rc.pool.clockNow()
	shouldClose := rc.retired && rc.activeRefs == 0
	rc.mu.Unlock()
	if shouldClose {
		rc.close()
	}
}

// retire marks rc as removed from the pool without interrupting active
// long-lived streams (activeRefs > 0). Idle connections (activeRefs == 0) close
// immediately; active ones close automatically when their last stream calls
// release().
func (rc *relayConn) retire() {
	rc.mu.Lock()
	rc.retired = true
	shouldClose := rc.activeRefs == 0
	rc.mu.Unlock()
	if shouldClose {
		rc.close()
	}
}

// ensureMux returns the connection's signal mux, opening it on first use
// without holding rc.mu across the network. Concurrent callers coalesce onto
// one in-flight open, so rc.retire(), rc.close(), and RelayPool.Reset() never
// deadlock on a stalled NewSession or Start("signal").
//
// If the caller's ctx ends (whether Canceled or DeadlineExceeded, e.g.
// probeUpgrade's short upgradeWindow), ensureMux returns errSessionAbandoned
// without touching rc so any live streams sharing rc survive. Only
// muxSetupTimeout expiring while ctx is still live retires rc and reports
// errRelayConnStalled.
func (rc *relayConn) ensureMux(ctx context.Context) (*relaySignalMux, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", errSessionAbandoned, err)
	}
	rc.mu.Lock()
	if rc.closed {
		rc.mu.Unlock()
		return nil, net.ErrClosed
	}
	if rc.mux != nil {
		m := rc.mux
		rc.mu.Unlock()
		return m, nil
	}
	call := rc.muxOpening
	if call == nil {
		call = &muxCall{done: make(chan struct{})}
		rc.muxOpening = call
		go rc.openMux(call)
	}
	rc.mu.Unlock()

	sctx, cancel := context.WithTimeout(ctx, rc.pool.effectiveMuxSetupTimeout())
	defer cancel()

	select {
	case <-call.done:
		if call.err != nil {
			return nil, call.err
		}
		return call.mux, nil
	case <-sctx.Done():
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("%w: %w", errSessionAbandoned, err)
		}
		// muxSetupTimeout expired while caller ctx is still live: retire rc
		// (closing immediately if idle, or keeping active streams alive if
		// activeRefs > 0) so withRelay retries on a fresh connection.
		if rc.pool != nil {
			rc.pool.retire(rc)
		} else {
			rc.retire()
		}
		return nil, fmt.Errorf("%w: %w", errRelayConnStalled, sctx.Err())
	}
}

func (rc *relayConn) unbindMux(m *relaySignalMux) {
	if m == nil {
		return
	}
	rc.mu.Lock()
	if rc.mux == m {
		rc.mux = nil
	}
	rc.mu.Unlock()
}

func (rc *relayConn) openMux(call *muxCall) {
	onStall := func() {
		if rc.pool != nil {
			rc.pool.retire(rc)
		} else {
			rc.retire()
		}
	}
	onDead := func(deadMux *relaySignalMux) {
		rc.unbindMux(deadMux)
	}
	m, err := newRelaySignalMux(rc.client, rc.pool, onStall, onDead)
	var lateMux *relaySignalMux
	startRead := false
	rc.mu.Lock()
	if err == nil {
		if rc.closed {
			lateMux = m
			m = nil
			err = net.ErrClosed
		} else {
			rc.mux = m
			startRead = true
		}
	}
	if rc.muxOpening == call {
		rc.muxOpening = nil
	}
	rc.mu.Unlock()
	if lateMux != nil {
		lateMux.close()
	}
	if startRead {
		m.start()
	}
	call.mux = m
	call.err = err
	close(call.done)
}

// startKeepAlive launches a background goroutine that periodically probes the
// underlying SSH connection with "keepalive@openssh.com" global requests. On
// send error or reply timeout it drops and closes rc so subsequent operations
// dial fresh. A server reply with ok=false and err=nil still indicates a live
// connection.
func (rc *relayConn) startKeepAlive() {
	if rc.client == nil {
		return
	}
	interval := rc.pool.effectiveKeepAliveInterval()
	timeout := rc.pool.effectiveKeepAliveTimeout()
	stop := make(chan struct{})
	rc.mu.Lock()
	if rc.closed {
		rc.mu.Unlock()
		return
	}
	rc.keepAliveStop = stop
	rc.mu.Unlock()
	go rc.keepAliveLoop(interval, timeout, stop)
}

func (rc *relayConn) keepAliveLoop(interval, timeout time.Duration, stop <-chan struct{}) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		errCh := make(chan error, 1)
		go func() {
			_, _, err := rc.client.SendRequest("keepalive@openssh.com", true, nil)
			errCh <- err
		}()
		timer := time.NewTimer(timeout)
		select {
		case err := <-errCh:
			timer.Stop()
			if err != nil {
				rc.dropDead()
				return
			}
		case <-timer.C:
			rc.dropDead()
			return
		case <-stop:
			timer.Stop()
			return
		}
	}
}

func (rc *relayConn) dropDead() {
	if rc.pool != nil {
		rc.pool.drop(rc)
	} else {
		rc.close()
	}
}

// close tears down the connection and its mux. It is idempotent.
func (rc *relayConn) close() {
	rc.closeOnce.Do(func() {
		rc.mu.Lock()
		rc.closed = true
		m := rc.mux
		rc.mux = nil
		stop := rc.keepAliveStop
		rc.keepAliveStop = nil
		rc.mu.Unlock()
		if stop != nil {
			close(stop)
		}
		if m != nil {
			m.close()
		}
		if rc.client != nil {
			_ = rc.client.Close()
		}
	})
}
