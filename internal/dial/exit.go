package dial

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/quic-go/quic-go"
)

// ExitConn owns a live DirectALPNExit ("tunn-exit/1") QUIC connection
// together with its underlying UDP/QUIC transports (direct and Geneve
// peer-relay). Callers must invoke Close when finished so all sockets,
// transports, and reader goroutines are torn down cleanly.
type ExitConn struct {
	Conn     *quic.Conn
	PathKind string

	closeOnce sync.Once
	closeFn   func() error
}

// Close closes the QUIC connection and unconditionally tears down the
// underlying UDP/QUIC transports (tr, relayTr, genevePC, pc, udpCancel)
// before returning. Safe to call multiple times.
func (e *ExitConn) Close() error {
	if e == nil {
		return nil
	}
	var err error
	e.closeOnce.Do(func() {
		if e.closeFn != nil {
			err = e.closeFn()
		} else if e.Conn != nil {
			err = e.Conn.CloseWithError(0, "")
		}
	})
	return err
}

// DialExitQUIC establishes a strictly QUIC-only DirectALPNExit connection to
// cfg.Target over direct, direct-wan, or in-room peer-relay paths.
//
// It never falls back to the central TCP relay, never uses internal/resume,
// and bypasses DirectALPN3 warm-LAN, mDNS, and TLS session-ticket paths.
func DialExitQUIC(ctx context.Context, cfg Config) (*ExitConn, error) {
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	if cfg.RelayTransport == nil && cfg.learnPeer == nil {
		return nil, errors.New("tunn.sh: RelayTransport is required")
	}
	port := cfg.Port
	if port == "" {
		port = "22"
	}
	r := &runner{
		cfg:          cfg,
		transport:    cfg.RelayTransport,
		port:         port,
		exitMode:     true,
		udpTransport: udpTransport{newSocket: cfg.newSocket, hasPublicV6: cfg.hasPublicV6, hasLocalV6: cfg.hasLocalV6},
	}

	// Pass context.Background() (not the bounded dial ctx) to initUDP so
	// canceling the dial context does not kill readNonQUIC / genevePC.Deliver
	// on a live peer-relay *ExitConn.
	if err := r.initUDP(context.Background(), &r.waiter); err != nil {
		return nil, err
	}
	handedOff := false
	defer func() {
		if !handedOff {
			r.shutdownUDP()
		}
	}()

	r.token = newToken()
	defer r.clearPendingPunch()

	p, err := r.learnNoEarly(ctx)
	if err != nil {
		return nil, err
	}
	if p.token != "" {
		r.token = p.token
	}
	if p.hostPub == nil {
		return nil, errors.New("dial: exit target missing host key")
	}
	r.tlsx = pinTLSExit(p.hostPub, r.token)

	w, _, err := r.runRace(ctx, p, raceOpts{
		allowRelay:     false,
		allowPeerRelay: true,
	})
	if err != nil {
		return nil, err
	}
	if w == nil || w.qconn == nil {
		return nil, &noPathError{target: cfg.Target}
	}

	ru := r.retireActiveUDPBundle(w.qconn)
	handedOff = true
	qconn := w.qconn
	return &ExitConn{
		Conn:     qconn,
		PathKind: w.kind,
		closeFn: func() error {
			cerr := qconn.CloseWithError(0, "")
			if ru != nil {
				r.removeRetired(ru)
				ru.close()
			}
			return cerr
		},
	}, nil
}
