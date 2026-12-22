package dial

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link/internal/geneve"
)

type exitTransport struct {
	tr *quic.Transport
	pc net.PacketConn
}

// ExitConn owns a live DirectALPNExit ("tunn-exit/1") QUIC connection
// together with its underlying direct UDP/QUIC transports. Callers must invoke
// Close when finished so all sockets, transports, and reader goroutines are
// torn down cleanly.
type ExitConn struct {
	Conn      *quic.Conn
	PathKind  string
	RelayName string

	closeOnce sync.Once
	closeErr  error
	closed    atomic.Bool
	closeFn   func() error

	newSocket      func() (net.PacketConn, error)
	listenUDP      func(network, addr string) (net.PacketConn, error)
	socketControl  func(network, address string, c syscall.RawConn) error
	migrateTimeout time.Duration
	remoteAddr     net.Addr
	peerIP         netip.Addr

	trMu            sync.Mutex
	trClosed        bool
	activeLocalAddr string
	transports      []exitTransport

	migMu     sync.Mutex
	migClosed bool
	migCancel context.CancelFunc
	migDone   chan struct{}

	autoMu      sync.Mutex
	autoStarted bool
	autoCancel  context.CancelFunc
	autoDone    chan struct{}
}

// closeCore performs the idempotent shutdown of ExitConn without waiting on
// autoDone, so it is safe to call from the auto-migrate goroutine itself
// (fail-fast close on roam failure) as well as from Close.
func (e *ExitConn) closeCore() error {
	e.closeOnce.Do(func() {
		e.closed.Store(true)

		e.autoMu.Lock()
		autoCancel := e.autoCancel
		e.autoMu.Unlock()
		if autoCancel != nil {
			autoCancel()
		}

		e.migMu.Lock()
		e.migClosed = true
		migCancel := e.migCancel
		migDone := e.migDone
		e.migMu.Unlock()
		if migCancel != nil {
			migCancel()
		}

		if e.closeFn != nil {
			e.closeErr = e.closeFn()
		} else if e.Conn != nil {
			e.closeErr = e.Conn.CloseWithError(0, "")
		}

		if migDone != nil {
			<-migDone
		}

		e.trMu.Lock()
		e.trClosed = true
		transports := e.transports
		e.transports = nil
		e.trMu.Unlock()

		for _, t := range transports {
			if t.tr != nil {
				_ = t.tr.Close()
			}
			if t.pc != nil {
				_ = t.pc.Close()
			}
		}
	})
	return e.closeErr
}

// PeerIP returns the underlying peer IP targeted by this exit connection:
// for peer-relay exits the relay candidate IP unwrapped from the Geneve
// address, and for direct/direct-wan exits the exit node's UDP remote IP.
func (e *ExitConn) PeerIP() netip.Addr {
	if e == nil {
		return netip.Addr{}
	}
	if e.peerIP.IsValid() {
		return e.peerIP.Unmap()
	}
	if e.remoteAddr != nil {
		if ip := peerIPFromAddr(e.remoteAddr); ip.IsValid() {
			return ip
		}
	}
	if e.Conn != nil {
		return peerIPFromAddr(e.Conn.RemoteAddr())
	}
	return netip.Addr{}
}

func peerIPFromAddr(addr net.Addr) netip.Addr {
	if addr == nil {
		return netip.Addr{}
	}
	switch a := addr.(type) {
	case geneve.Addr:
		if a.Relay.IsValid() {
			return a.Relay.Addr().Unmap()
		}
	case *geneve.Addr:
		if a != nil && a.Relay.IsValid() {
			return a.Relay.Addr().Unmap()
		}
	case *net.UDPAddr:
		if a != nil && a.Zone == "" {
			if ip, ok := netip.AddrFromSlice(a.IP); ok {
				return ip.Unmap()
			}
		}
	case *net.TCPAddr:
		if a != nil && a.Zone == "" {
			if ip, ok := netip.AddrFromSlice(a.IP); ok {
				return ip.Unmap()
			}
		}
	}
	return netip.Addr{}
}

// Close closes the QUIC connection, stops any auto-migration goroutine, and
// unconditionally tears down all underlying UDP/QUIC transports (initial and
// migrated/retired) before returning. Safe to call multiple times.
func (e *ExitConn) Close() error {
	if e == nil {
		return nil
	}
	err := e.closeCore()
	e.autoMu.Lock()
	autoDone := e.autoDone
	e.autoMu.Unlock()
	if autoDone != nil {
		<-autoDone
	}
	return err
}

// DialExitQUIC establishes a strictly QUIC-only DirectALPNExit connection to
// cfg.Target over direct, direct-wan, or amp peer-relay paths.
//
// Amp peer relays (offers with Amp == true) are allowed; in-room
// peer relays and the central TCP relay are never used. It also never uses
// internal/x/link/internal/resume and bypasses DirectALPN3 warm-LAN, mDNS,
// and TLS session-ticket paths.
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
		udpTransport: udpTransport{newSocket: cfg.newSocket, listenUDP: cfg.ListenUDP, socketControl: cfg.SocketControl, hasPublicV6: cfg.hasPublicV6, hasLocalV6: cfg.hasLocalV6},
	}

	// Pass context.Background() (not the bounded dial ctx) to initUDP so the
	// underlying UDP bundle's lifetime is bound to ExitConn.Close() rather than
	// the dial timeout.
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

	var skipPeerRelays map[string]bool
	for _, raw := range cfg.ExcludePeerRelays {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if skipPeerRelays == nil {
			skipPeerRelays = make(map[string]bool, len(cfg.ExcludePeerRelays))
		}
		skipPeerRelays[name] = true
	}

	w, _, err := r.runRace(ctx, p, raceOpts{
		allowRelay:     false,
		allowPeerRelay: !cfg.DirectOnly,
		eagerPeerRelay: cfg.PeerRelayOnly && !cfg.DirectOnly,
		skipDirectIPs:  cfg.SkipDirectIPs,
		skipPeerRelays: skipPeerRelays,
		peerRelayOnly:  cfg.PeerRelayOnly && !cfg.DirectOnly,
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
	var initLocalAddr string
	if la := qconn.LocalAddr(); la != nil {
		initLocalAddr = la.String()
	}
	peerIP := w.peerIP
	if !peerIP.IsValid() {
		peerIP = peerIPFromAddr(qconn.RemoteAddr())
	}
	if w.kind == "peer-relay" {
		r.reportPeerEndpoint(peerIP)
	}
	return &ExitConn{
		Conn:            qconn,
		PathKind:        w.kind,
		RelayName:       w.relayName,
		newSocket:       cfg.newSocket,
		listenUDP:       cfg.ListenUDP,
		socketControl:   cfg.SocketControl,
		migrateTimeout:  cfg.ActiveMigrateTimeout,
		remoteAddr:      qconn.RemoteAddr(),
		peerIP:          peerIP,
		activeLocalAddr: initLocalAddr,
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
