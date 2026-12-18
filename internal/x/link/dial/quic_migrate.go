package dial

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/netwin"
)

var (
	errSameLocalAddr = errors.New("dial: active migrate bind returned active socket")
	errConnNotReady  = errors.New("dial: QUIC connection not ready for active migration")
)

type quicMigrateStatus uint8

const (
	quicMigrateSuccess quicMigrateStatus = iota
	quicMigrateNotReady
	quicMigrateBindFailed
	quicMigrateSameLocalAddr
	quicMigrateAddPathFailed
	quicMigrateProbeFailed
	quicMigrateAborted
	quicMigrateGateRejected
	quicMigrateSwitchFailed
)

// preparedQUICPath holds a freshly bound UDP socket and QUIC path returned by
// qconn.AddPath, ready for a 1-RTT path.Probe + path.Switch.
type preparedQUICPath struct {
	oldAddr string
	newPC   net.PacketConn
	newTR   *quic.Transport
	path    *quic.Path
}

// quicMigrateOpts configures a single stateless 1-RTT QUIC active path
// migration via probeAndSwitchQUICPath or probeAndSwitchPreparedPath.
type quicMigrateOpts struct {
	// bind allocates a fresh local UDP socket. Defaults to bindDefaultUDP.
	bind func() (net.PacketConn, error)
	// currentLocalAddr is the caller's known active local socket address, used
	// to detect same-socket binds without calling qconn.LocalAddr() (which in
	// quic-go races with an asynchronous path.Switch on Conn.run). When empty,
	// falls back to qconn.LocalAddr().
	currentLocalAddr string
	// timeout bounds path.Probe. When <= 0, defaults to quicActiveMigrateTimeout.
	timeout time.Duration
	// withTimeout creates the bounded probe context. Defaults to context.WithTimeout.
	withTimeout func(context.Context, time.Duration) (context.Context, context.CancelFunc)
	// now returns the current time for probe RTT measurement. Defaults to time.Now.
	now func() time.Time
	// beforeSwitch is an optional check consulted after path.Probe succeeds and
	// before gate/path.Switch. Returning false aborts and retires the path.
	beforeSwitch func() bool
	// gate is an optional RTT gate consulted after path.Probe succeeds and
	// before path.Switch. Returning false rejects and retires the path.
	gate func(probeRTT time.Duration) bool
	// retire defers closing (tr, pc) tied to qconn's lifetime. It is called
	// whenever path.Probe has started and migration does not land, because in
	// quic-go closing newTR while qconn is alive destroys qconn.
	retire func(tr *quic.Transport, pc net.PacketConn)
}

type quicMigrateResult struct {
	status   quicMigrateStatus
	oldAddr  string
	newPC    net.PacketConn
	newTR    *quic.Transport
	probeRTT time.Duration
	err      error
}

// quicConnReadyForMigrate reports whether qconn is non-nil, alive, and has
// completed its QUIC handshake.
func quicConnReadyForMigrate(qconn *quic.Conn) bool {
	if qconn == nil || qconn.Context().Err() != nil {
		return false
	}
	select {
	case <-qconn.HandshakeComplete():
		return true
	default:
		return false
	}
}

// quicActiveMigrateTimeout computes the 1-RTT path probe deadline: override
// when > 0, otherwise max(DefaultActiveMigrateTimeout, RTT*3) capped at
// maxActiveMigrateTimeout.
func quicActiveMigrateTimeout(qconn *quic.Conn, override, lastRTT time.Duration) time.Duration {
	if override > 0 {
		return override
	}
	curRTT := lastRTT
	if qconn != nil {
		stats := qconn.ConnectionStats()
		curRTT = max(curRTT, stats.SmoothedRTT, stats.LatestRTT)
	}
	d := max(DefaultActiveMigrateTimeout, curRTT*activeMigrateRTTMultiplier)
	if d > maxActiveMigrateTimeout {
		return maxActiveMigrateTimeout
	}
	return d
}

// bindDefaultUDP binds an ephemeral local UDP socket with tuned buffers.
func bindDefaultUDP() (net.PacketConn, error) {
	pc, err := net.ListenUDP("udp", &net.UDPAddr{})
	if err != nil {
		return nil, err
	}
	netwin.TuneUDPBuffers(pc)
	return pc, nil
}

// prepareQUICPath binds a new UDP socket, wraps it in a *quic.Transport, and
// calls qconn.AddPath. If AddPath fails (before Probe has registered qconn in
// newTR.handlers), newTR and newPC are closed immediately. If bind returns a
// socket with the same local address as qconn's current socket, newPC is NOT
// closed (it may be the active socket from a test seam).
func prepareQUICPath(qconn *quic.Conn, currentLocalAddr string, bind func() (net.PacketConn, error)) (*preparedQUICPath, quicMigrateStatus, error) {
	if !quicConnReadyForMigrate(qconn) {
		return nil, quicMigrateNotReady, errConnNotReady
	}
	if bind == nil {
		bind = bindDefaultUDP
	}
	oldAddr := currentLocalAddr
	if oldAddr == "" {
		if la := qconn.LocalAddr(); la != nil {
			oldAddr = la.String()
		}
	}
	newPC, err := bind()
	if err != nil {
		return nil, quicMigrateBindFailed, err
	}
	if newPC.LocalAddr() != nil && oldAddr != "" && newPC.LocalAddr().String() == oldAddr {
		return nil, quicMigrateSameLocalAddr, errSameLocalAddr
	}
	newTR := &quic.Transport{Conn: newPC}
	path, err := qconn.AddPath(newTR)
	if err != nil {
		_ = newTR.Close()
		_ = newPC.Close()
		return nil, quicMigrateAddPathFailed, err
	}
	return &preparedQUICPath{
		oldAddr: oldAddr,
		newPC:   newPC,
		newTR:   newTR,
		path:    path,
	}, quicMigrateSuccess, nil
}

// probeAndSwitchPreparedPath runs the 1-RTT path.Probe, optional beforeSwitch
// and gate checks, and path.Switch on a preparedQUICPath. Once path.Probe
// starts, any failure/rejection/abort calls path.Close and opts.retire instead
// of closing newTR immediately, preserving qconn's lifetime invariant.
func probeAndSwitchPreparedPath(ctx context.Context, qconn *quic.Conn, p *preparedQUICPath, opts quicMigrateOpts) quicMigrateResult {
	withTimeout := opts.withTimeout
	if withTimeout == nil {
		withTimeout = context.WithTimeout
	}
	now := opts.now
	if now == nil {
		now = time.Now
	}
	timeout := opts.timeout
	if timeout <= 0 {
		timeout = quicActiveMigrateTimeout(qconn, 0, 0)
	}

	retire := func() {
		_ = p.path.Close()
		// Probe registered qconn in newTR.handlers; closing newTR immediately
		// would destroy qconn. Retire it tied to qconn's lifetime instead.
		if opts.retire != nil {
			opts.retire(p.newTR, p.newPC)
		}
	}

	pctx, pcancel := withTimeout(ctx, timeout)
	// Abort the probe immediately if qconn dies mid-probe so callers do not
	// stall for the remainder of timeout while redial or close waits.
	stopCancel := context.AfterFunc(qconn.Context(), pcancel)
	start := now()
	err := p.path.Probe(pctx)
	probeRTT := clampRTT(now().Sub(start))
	stopCancel()
	pcancel()
	if err != nil {
		retire()
		return quicMigrateResult{
			status:  quicMigrateProbeFailed,
			oldAddr: p.oldAddr,
			err:     err,
		}
	}

	if opts.beforeSwitch != nil && !opts.beforeSwitch() {
		retire()
		return quicMigrateResult{
			status:   quicMigrateAborted,
			oldAddr:  p.oldAddr,
			probeRTT: probeRTT,
		}
	}

	if opts.gate != nil && !opts.gate(probeRTT) {
		retire()
		return quicMigrateResult{
			status:   quicMigrateGateRejected,
			oldAddr:  p.oldAddr,
			probeRTT: probeRTT,
		}
	}

	if err := p.path.Switch(); err != nil {
		retire()
		return quicMigrateResult{
			status:  quicMigrateSwitchFailed,
			oldAddr: p.oldAddr,
			err:     err,
		}
	}

	return quicMigrateResult{
		status:   quicMigrateSuccess,
		oldAddr:  p.oldAddr,
		newPC:    p.newPC,
		newTR:    p.newTR,
		probeRTT: probeRTT,
	}
}

// probeAndSwitchQUICPath performs a complete stateless 1-RTT QUIC active path
// migration (bind -> AddPath -> Probe -> optional beforeSwitch/gate -> Switch).
func probeAndSwitchQUICPath(ctx context.Context, qconn *quic.Conn, opts quicMigrateOpts) quicMigrateResult {
	prep, status, err := prepareQUICPath(qconn, opts.currentLocalAddr, opts.bind)
	if status != quicMigrateSuccess {
		oldAddr := opts.currentLocalAddr
		if oldAddr == "" && qconn != nil {
			if la := qconn.LocalAddr(); la != nil {
				oldAddr = la.String()
			}
		}
		return quicMigrateResult{
			status:  status,
			oldAddr: oldAddr,
			err:     err,
		}
	}
	return probeAndSwitchPreparedPath(ctx, qconn, prep, opts)
}
