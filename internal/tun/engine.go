package tun

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"

	"gvisor.dev/gvisor/pkg/tcpip/stack"

	"tunn.sh/internal/exitroute"
)

// Stats holds a point-in-time snapshot of Engine counters.
type Stats struct {
	ActiveTCP   int64
	TotalTCP    uint64
	ActiveUDP   int64
	TotalUDP    uint64
	DNSQueries  uint64
	FakeIPAlloc uint64
	RxBytes     uint64
	TxBytes     uint64
}

// Engine runs the pure-Go L3/L4 TUN dataplane bridging a wireguard-go
// tun.Device to gVisor's netstack, built-in Fake-IP DNS, and tunn.sh's
// exitroute/exit/node/direct dialers.
type Engine struct {
	cfg     Config
	router  *exitroute.Router
	fakeIPs *fakeIPPool
	realIPs *realIPCache
	dns     *dnsHandler

	linkEP *tunLinkEndpoint
	stack  *stack.Stack
	tcpSem chan struct{}

	ctx     context.Context
	cancel  context.CancelFunc
	closeMu sync.RWMutex
	closed  bool
	wg      sync.WaitGroup

	activeTCP  atomic.Int64
	totalTCP   atomic.Uint64
	activeUDP  atomic.Int64
	totalUDP   atomic.Uint64
	dnsQueries atomic.Uint64
	fakeAllocs atomic.Uint64
	rxBytes    atomic.Uint64
	txBytes    atomic.Uint64

	closeOnce sync.Once
}

// Start creates and starts a TUN Engine using cfg.Device (or opening cfg.FD).
func Start(cfg Config) (*Engine, error) {
	explicitUpstreamDNS := strings.TrimSpace(cfg.UpstreamDNS)
	cfg.applyDefaults()

	dev := cfg.Device
	if dev == nil {
		if cfg.FD <= 0 {
			return nil, errors.New("tun: either Config.Device or Config.FD > 0 is required")
		}
		var err error
		dev, err = OpenTUNFromFD(cfg.FD, cfg.MTU)
		if err != nil {
			return nil, err
		}
	}

	fakeIPs, err := newFakeIPPool(cfg.FakeIPPrefix, cfg.DNSAddr, cfg.FakeIPPoolSize)
	if err != nil {
		if cfg.Device == nil {
			_ = dev.Close()
		}
		return nil, err
	}
	realIPs := newRealIPCache(realIPCacheLimit, realIPCacheTTL)

	ctx, cancel := context.WithCancel(context.Background())
	e := &Engine{
		cfg:     cfg,
		router:  cfg.Router,
		fakeIPs: fakeIPs,
		realIPs: realIPs,
		tcpSem:  make(chan struct{}, cfg.MaxInFlightTCP),
		ctx:     ctx,
		cancel:  cancel,
	}
	e.dns = &dnsHandler{
		router:      e.router,
		fakeIPs:     fakeIPs,
		realIPs:     realIPs,
		upstreamDNS: explicitUpstreamDNS,
		protectFD:   cfg.ProtectFD,
		queries:     &e.dnsQueries,
		fakeAllocs:  &e.fakeAllocs,
	}

	linkEP := newTUNLinkEndpoint(dev, cfg.MTU, &e.rxBytes, &e.txBytes)
	s, err := e.buildStack(linkEP)
	if err != nil {
		cancel()
		linkEP.Close()
		linkEP.Wait()
		return nil, err
	}
	e.linkEP = linkEP
	e.stack = s
	return e, nil
}

// SetRoutePolicy atomically updates the routing policy without restarting Engine.
func (e *Engine) SetRoutePolicy(p exitroute.Policy) {
	if e == nil || e.router == nil {
		return
	}
	e.router.SetPolicy(p)
}

// Policy returns the engine's current routing policy.
func (e *Engine) Policy() exitroute.Policy {
	if e == nil || e.router == nil {
		return exitroute.Policy{Mode: exitroute.ModeAll}
	}
	return e.router.Policy()
}

// Stats returns a snapshot of the engine's live counters.
func (e *Engine) Stats() Stats {
	if e == nil {
		return Stats{}
	}
	return Stats{
		ActiveTCP:   e.activeTCP.Load(),
		TotalTCP:    e.totalTCP.Load(),
		ActiveUDP:   e.activeUDP.Load(),
		TotalUDP:    e.totalUDP.Load(),
		DNSQueries:  e.dnsQueries.Load(),
		FakeIPAlloc: e.fakeAllocs.Load(),
		RxBytes:     e.rxBytes.Load(),
		TxBytes:     e.txBytes.Load(),
	}
}

func (e *Engine) tryAddWorker() bool {
	e.closeMu.RLock()
	defer e.closeMu.RUnlock()
	if e.closed {
		return false
	}
	e.wg.Add(1)
	return true
}

// Close tears down the gVisor stack, TUN device, and all active TCP/UDP/DNS
// handlers cleanly. Safe to call multiple times.
func (e *Engine) Close() error {
	if e == nil {
		return nil
	}
	e.closeOnce.Do(func() {
		e.closeMu.Lock()
		e.closed = true
		e.closeMu.Unlock()

		e.cancel()
		if e.linkEP != nil {
			e.linkEP.Close()
		}
		if e.stack != nil {
			e.stack.Close()
			e.stack.Wait()
		}
		if e.linkEP != nil {
			e.linkEP.Wait()
		}
		e.wg.Wait()
	})
	return nil
}
