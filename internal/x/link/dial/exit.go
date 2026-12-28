package dial

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link/internal/geneve"
)

// ExitConn owns a live DirectALPNExit ("tunn-exit/1") QUIC connection
// together with its underlying direct UDP/QUIC bundles. Callers must invoke
// Close when finished so all sockets, transports, and reader goroutines are
// torn down cleanly.
type ExitConn struct {
	Conn      *quic.Conn
	PathKind  string
	RelayName string

	closeOnce  sync.Once
	closeErr   error
	closed     atomic.Bool
	roamClosed atomic.Bool

	newSocket      func() (net.PacketConn, error)
	listenUDP      func(network, addr string) (net.PacketConn, error)
	socketControl  func(network, address string, c syscall.RawConn) error
	migrateTimeout time.Duration
	remoteAddr     net.Addr
	peerIP         netip.Addr

	trMu            sync.Mutex
	trClosed        bool
	activeLocalAddr string
	initBundle      *udpBundle
	bundles         []*udpBundle
	onClose         func()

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

		if e.Conn != nil {
			e.closeErr = e.Conn.CloseWithError(0, "")
		}
		if e.onClose != nil {
			e.onClose()
		}

		if migDone != nil {
			<-migDone
		}

		e.trMu.Lock()
		e.trClosed = true
		initBundle := e.initBundle
		e.initBundle = nil
		bundles := e.bundles
		e.bundles = nil
		e.trMu.Unlock()

		initBundle.close()
		for _, b := range bundles {
			b.close()
		}
	})
	return e.closeErr
}

// ClosedByRoam reports whether this ExitConn was closed proactively by
// StartAutoMigrate in response to a network roam event (rather than a path or
// relay failure), so upper layers do not falsely poison degraded-relay caches.
func (e *ExitConn) ClosedByRoam() bool {
	return e != nil && e.roamClosed.Load()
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
// cfg.Target over direct, direct-wan, in-room peer-relay, or external AMP
// relay paths.
//
// Both in-room peer relays and external AMP relays act as blind Geneve UDP
// forwarders for end-to-end host-key-pinned DirectALPNExit QUIC; the central
// TCP relay is never used. It also never uses internal/x/link/internal/resume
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

	peerRelayOnly := cfg.PeerRelayOnly && !cfg.DirectOnly
	r.token = newToken()
	defer r.clearPendingPunch()

	var p peer
	if !peerRelayOnly {
		var err error
		p, err = r.learnNoEarly(ctx)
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
	}

	var skipPeerRelays map[string]bool
	for _, raw := range cfg.ExcludePeerRelays {
		name := normalizePeerRelayName(raw)
		if name == "" {
			continue
		}
		if skipPeerRelays == nil {
			skipPeerRelays = make(map[string]bool, len(cfg.ExcludePeerRelays))
		}
		skipPeerRelays[name] = true
	}

	w, _, err := r.runRace(ctx, p, raceOpts{
		allowRelay:              false,
		allowPeerRelay:          !cfg.DirectOnly,
		eagerPeerRelay:          !cfg.DirectOnly,
		deferPeerRelayForDirect: !cfg.DirectOnly && !peerRelayOnly,
		skipDirectIPs:           cfg.SkipDirectIPs,
		skipPeerRelays:          skipPeerRelays,
		peerRelayOnly:           peerRelayOnly,
	})
	if err != nil {
		return nil, err
	}
	if w == nil || w.qconn == nil {
		return nil, &noPathError{target: cfg.Target}
	}

	initBundle := r.detachBundle()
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
		initBundle:      initBundle,
		onClose:         w.onClose,
	}, nil
}
