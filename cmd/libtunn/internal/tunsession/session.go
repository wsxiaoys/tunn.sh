// Package tunsession orchestrates a managed mobile/desktop TUN VPN session,
// wiring internal/tun.Engine with exit.Client, an internal/tnet.Client for
// outbound room-node and exit-node dialing, and socket protection / Darwin
// interface binding.
package tunsession

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
	wgtun "golang.zx2c4.com/wireguard/tun"

	"tunn.sh/internal/device"
	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/tnet"
	"tunn.sh/internal/tun"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/netiface"
)

const (
	defaultSetExitTimeout = 15 * time.Second
	defaultMemLogInterval = 60 * time.Second
)

// Client is the consumer-side interface satisfied by *tnet.Client for outbound
// room-node and exit-node dialing.
type Client interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
	ExitClientConfig(logw io.Writer, onStatusChange func(exit.ExitNode, exit.Status)) exit.ClientConfig
	SetNodes(nodes []tnet.Node)
	NotifyNetworkChange()
	Close() error
}

var _ Client = (*tnet.Client)(nil)

// Config configures a managed TUN VPN session.
type Config struct {
	Device                wgtun.Device
	MTU                   int
	Relay                 string
	Signer                ssh.Signer
	HostKeyPin            string
	Nodes                 []exitdial.NodeEntry
	ExitNode              string
	RoutePolicy           exitroute.Policy
	UpstreamDNS           string
	InitialInterfaceIndex uint32
	RewriteHosts          []string
	Cache                 link.CacheStore
	SetExitTimeout        time.Duration
	// Optional TUN engine sizing overrides (zero leaves internal/tun defaults).
	TCPCopyBufferSize       int
	TCPReceiveBufferSize    int
	TCPReceiveBufferMaxSize int
	TCPSendBufferSize       int
	TCPSendBufferMaxSize    int
	MaxInFlightTCP          int
	MaxInFlightUDP          int
	UDPIdleTimeout          time.Duration
	// IdleMemoryReleaseThreshold, when > 0, triggers debug.FreeOSMemory() on
	// the periodic mem tick whenever HeapIdle - HeapReleased exceeds this
	// threshold (even when diagnostic logging is disabled).
	IdleMemoryReleaseThreshold uint64
	// MemLogInterval controls how often the session logs Go heap, goroutine,
	// and active TUN connection watermarks to Log (and evaluates
	// IdleMemoryReleaseThreshold). Zero defaults to 60s; negative values
	// disable periodic ticks (the final watermark on Close is still emitted).
	MemLogInterval time.Duration
	Log            io.Writer

	// readMemStats and freeOSMemory override runtime.ReadMemStats and
	// debug.FreeOSMemory for deterministic unit tests.
	readMemStats func(*runtime.MemStats)
	freeOSMemory func()

	// ProtectOverride, if non-nil, is queried on every ProtectFD call. When it
	// returns a non-nil callback (e.g. Android VpnService.protect), that
	// callback takes precedence over Darwin's InterfaceBinder.
	ProtectOverride func() func(int) error

	// OnExitStatus, if non-nil, is called whenever the exit client's
	// (selected node name, transport status) changes.
	OnExitStatus func(node string, status exit.Status)

	// OpenClient overrides tnet.Open for opening the session's outbound client.
	// Optional; nil uses tnet.Open. Intended for unit tests.
	OpenClient func(tnet.Config) (Client, error)
}

// Status is a live snapshot of a running Session.
type Status struct {
	Node   string
	Status exit.Status
	Policy string
	Stats  tun.Stats
}

type mirroredNode struct {
	entry exitdial.NodeEntry
	pub   ssh.PublicKey
}

// Session owns a running TUN Engine together with its exit client, tnet
// outbound client, room-node mirror, and socket protection / interface binder.
type Session struct {
	engine                  atomic.Pointer[tun.Engine]
	exitClient              *exit.Client
	binder                  *tun.InterfaceBinder
	client                  Client
	protectOverride         func() func(int) error
	logw                    io.Writer
	idleMemReleaseThreshold uint64
	readMemStats            func(*runtime.MemStats)
	freeOSMemory            func()

	nodesMu sync.Mutex
	nodes   map[string]mirroredNode

	restoreNAT64Lookup func()

	ctx        context.Context
	cancel     context.CancelFunc
	memLogDone chan struct{}

	closeOnce sync.Once
}

// Start starts a managed TUN Session on cfg.Device. On error, cfg.Device is
// closed before returning.
func Start(cfg Config) (*Session, error) {
	if cfg.Device == nil {
		return nil, errors.New("tun: nil device")
	}
	device.QuietStdLog()

	cache := cfg.Cache
	if cache == nil {
		cache = device.NewMemStore()
	}
	logw := cfg.Log
	if logw == nil {
		logw = io.Discard
	}
	setExitTimeout := cfg.SetExitTimeout
	if setExitTimeout <= 0 {
		setExitTimeout = defaultSetExitTimeout
	}

	sessionLogf(logw, "tun: start mtu=%d policy=%s exit=%s", cfg.MTU, cfg.RoutePolicy.String(), strings.TrimSpace(cfg.ExitNode))

	readMemStats := cfg.readMemStats
	if readMemStats == nil {
		readMemStats = runtime.ReadMemStats
	}
	freeOSMemory := cfg.freeOSMemory
	if freeOSMemory == nil {
		freeOSMemory = debug.FreeOSMemory
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &Session{
		binder:                  &tun.InterfaceBinder{},
		protectOverride:         cfg.ProtectOverride,
		logw:                    logw,
		idleMemReleaseThreshold: cfg.IdleMemoryReleaseThreshold,
		readMemStats:            readMemStats,
		freeOSMemory:            freeOSMemory,
		ctx:                     ctx,
		cancel:                  cancel,
	}
	if cfg.InitialInterfaceIndex != 0 {
		s.binder.SetInterfaceIndex(cfg.InitialInterfaceIndex)
		sessionLogf(logw, "tun: initial interface %d", cfg.InitialInterfaceIndex)
	}

	open := cfg.OpenClient
	if open == nil {
		open = func(c tnet.Config) (Client, error) { return tnet.Open(ctx, c) }
	}
	client, err := open(tnet.Config{
		Relay:         cfg.Relay,
		Signer:        cfg.Signer,
		HostKeyPin:    cfg.HostKeyPin,
		Cache:         cache,
		SocketControl: tun.ProtectControl(s.ProtectFD),
		Resolver: func() *net.Resolver {
			if eng := s.engine.Load(); eng != nil {
				return eng.DirectResolver()
			}
			return nil
		},
		ResolveDirect: func(ctx context.Context, host string) (netip.Addr, error) {
			if eng := s.engine.Load(); eng != nil {
				return eng.ResolveDirectIP(ctx, host)
			}
			return netip.Addr{}, errors.New("tun: engine unavailable")
		},
		OnBypassIP: func(ip netip.Addr) {
			if eng := s.engine.Load(); eng != nil {
				eng.AddBypassIP(ip)
			}
		},
		Logf: func(format string, args ...any) {
			sessionLogf(logw, format, args...)
		},
	})
	if err != nil {
		sessionLogf(logw, "tun: start open client failed err=%v", err)
		cancel()
		_ = cfg.Device.Close()
		return nil, err
	}
	s.client = client

	var onStatusChange func(exit.ExitNode, exit.Status)
	if cfg.OnExitStatus != nil {
		cb := cfg.OnExitStatus
		onStatusChange = func(node exit.ExitNode, status exit.Status) {
			cb(node.Name, status)
		}
	}
	s.exitClient = exit.NewClient(client.ExitClientConfig(logw, onStatusChange))
	s.UpdateNodes(cfg.Nodes)

	router := exitroute.New(cfg.RoutePolicy)
	router.SetDirectHosts(exitdial.DirectHosts())
	engineDirectHosts := exitdial.DirectHosts(cfg.Relay)
	eng, err := tun.Start(tun.Config{
		Device:                  cfg.Device,
		MTU:                     cfg.MTU,
		UpstreamDNS:             strings.TrimSpace(cfg.UpstreamDNS),
		ProtectFD:               s.ProtectFD,
		Router:                  router,
		Exit:                    s.exitClient,
		DialNode:                s.DialNode,
		TCPCopyBufferSize:       cfg.TCPCopyBufferSize,
		TCPReceiveBufferSize:    cfg.TCPReceiveBufferSize,
		TCPReceiveBufferMaxSize: cfg.TCPReceiveBufferMaxSize,
		TCPSendBufferSize:       cfg.TCPSendBufferSize,
		TCPSendBufferMaxSize:    cfg.TCPSendBufferMaxSize,
		MaxInFlightTCP:          cfg.MaxInFlightTCP,
		MaxInFlightUDP:          cfg.MaxInFlightUDP,
		UDPIdleTimeout:          cfg.UDPIdleTimeout,
		DirectHosts:             engineDirectHosts,
		Log:                     logw,
	})
	if err != nil {
		sessionLogf(logw, "tun: start failed err=%v", err)
		_ = cfg.Device.Close()
		s.Close()
		return nil, err
	}
	s.engine.Store(eng)
	s.restoreNAT64Lookup = netiface.SetNAT64Lookup(eng.DirectResolver().LookupNetIP)
	netiface.WarmNAT64()
	if len(cfg.RewriteHosts) > 0 {
		eng.SetRewriteHosts(cfg.RewriteHosts)
		sessionLogf(logw, "tun: rewrite hosts count=%d", len(cfg.RewriteHosts))
	}

	if strings.TrimSpace(cfg.ExitNode) != "" {
		selCtx, selCancel := context.WithTimeout(ctx, setExitTimeout)
		_, _, err := s.SetExit(selCtx, cfg.ExitNode)
		selCancel()
		if err != nil {
			sessionLogf(logw, "tun: start set exit failed node=%s err=%v", strings.TrimSpace(cfg.ExitNode), err)
			s.Close()
			return nil, err
		}
	}

	memInterval := cfg.MemLogInterval
	if memInterval == 0 {
		memInterval = defaultMemLogInterval
	}
	if memInterval > 0 {
		done := make(chan struct{})
		s.memLogDone = done
		go func() {
			defer close(done)
			ticker := time.NewTicker(memInterval)
			defer ticker.Stop()
			for {
				select {
				case <-s.ctx.Done():
					return
				case <-ticker.C:
					s.logMemStats(true)
				}
			}
		}()
	}

	return s, nil
}

// Context returns the session's lifecycle context, cancelled on Close.
func (s *Session) Context() context.Context { return s.ctx }

// ProtectFD protects an outbound socket file descriptor from VPN routing loops.
func (s *Session) ProtectFD(fd int) error {
	if s.protectOverride != nil {
		if fn := s.protectOverride(); fn != nil {
			return fn(fd)
		}
	}
	return s.binder.ProtectFD(fd)
}

// InterfaceIndex returns the currently bound Darwin physical interface index.
func (s *Session) InterfaceIndex() uint32 {
	return s.binder.InterfaceIndex()
}

// UpdateNodes replaces the room node list atomically, forwarding the updated
// list to the tnet client and clearing the active exit selection if its host
// key changed or disappeared.
func (s *Session) UpdateNodes(nodes []exitdial.NodeEntry) {
	next := make(map[string]mirroredNode, len(nodes))
	tnetNodes := make([]tnet.Node, 0, len(nodes))
	for _, e := range nodes {
		tnetNodes = append(tnetNodes, tnet.Node{
			Name:    e.Name,
			HostKey: e.HostKey,
		})
		key := exitdial.NodeKey(e.Name)
		if key == "" {
			continue
		}
		var pub ssh.PublicKey
		if trimmed := strings.TrimSpace(e.HostKey); trimmed != "" {
			if parsed, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(trimmed)); err == nil && len(options) == 0 && strings.TrimSpace(string(rest)) == "" {
				pub = parsed
			}
		}
		next[key] = mirroredNode{
			entry: e,
			pub:   pub,
		}
	}

	s.nodesMu.Lock()
	s.nodes = next
	s.nodesMu.Unlock()

	if s.client != nil {
		s.client.SetNodes(tnetNodes)
	}
	s.syncExit()
}

func (s *Session) lookupNode(name string) (exitdial.NodeEntry, ssh.PublicKey, bool) {
	key := exitdial.NodeKey(name)
	if key == "" {
		return exitdial.NodeEntry{}, nil, false
	}
	s.nodesMu.Lock()
	mn, ok := s.nodes[key]
	s.nodesMu.Unlock()
	if !ok {
		return exitdial.NodeEntry{}, nil, false
	}
	return mn.entry, mn.pub, true
}

func (s *Session) syncExit() {
	if s.exitClient == nil {
		return
	}
	sel := s.exitClient.SelectedNode()
	if sel.Name == "" {
		return
	}
	entry, pub, ok := s.lookupNode(sel.Name)
	if !ok || pub == nil || strings.TrimSpace(entry.HostKey) == "" || strings.TrimSpace(entry.HostKey) != strings.TrimSpace(sel.HostKey) {
		s.exitClient.ClearIfSelected(sel)
	}
}

// SetExit selects (or clears, when nodeName is empty) the exit node.
func (s *Session) SetExit(ctx context.Context, nodeName string) (string, exit.Status, error) {
	if s.exitClient == nil {
		return "", exit.StatusIdle, errors.New("tun: exit client unavailable")
	}
	trimmed := strings.TrimSpace(nodeName)
	if trimmed == "" {
		st, err := s.exitClient.Select(ctx, exit.ExitNode{})
		return s.exitClient.SelectedNode().Name, st, err
	}
	entry, pub, ok := s.lookupNode(trimmed)
	if !ok {
		return s.exitClient.SelectedNode().Name, s.exitClient.Status(), fmt.Errorf("tun: unknown exit node %q", trimmed)
	}
	if pub == nil || strings.TrimSpace(entry.HostKey) == "" {
		return s.exitClient.SelectedNode().Name, s.exitClient.Status(), fmt.Errorf("tun: exit node %q has no pinned host key", entry.Name)
	}
	target := exit.ExitNode{
		Name:    entry.Name,
		HostKey: entry.HostKey,
	}
	st, err := s.exitClient.SelectOrClear(ctx, target)
	return s.exitClient.SelectedNode().Name, st, err
}

// SetRoutePolicy parses and atomically updates the exit routing policy.
func (s *Session) SetRoutePolicy(raw string) (string, error) {
	p, err := exitroute.ParsePolicy(raw)
	if err != nil {
		return "", err
	}
	if eng := s.engine.Load(); eng != nil {
		eng.SetRoutePolicy(p)
	}
	return p.String(), nil
}

// SetRewriteHosts replaces the set of <node>.tunn:<port> origins whose HTTP
// Host/Origin/Referer/Location headers are rewritten to localhost on the
// running TUN engine.
func (s *Session) SetRewriteHosts(origins []string) {
	if eng := s.engine.Load(); eng != nil {
		eng.SetRewriteHosts(origins)
	}
}

// SetUpstreamDNS atomically replaces the TUN engine's upstream DNS server list
// and resets any per-server cooldown state. An empty string reverts to the
// routing policy's built-in dual-stack defaults.
func (s *Session) SetUpstreamDNS(raw string) {
	trimmed := strings.TrimSpace(raw)
	label := trimmed
	if label == "" {
		label = "default"
	}
	sessionLogf(s.logw, "tun: set upstream dns=%s", label)
	if eng := s.engine.Load(); eng != nil {
		eng.SetUpstreamDNS(trimmed)
	}
}

// NotifyNetworkChange resets active direct UDP cone sockets (so subsequent
// datagrams immediately bind fresh sockets on the new physical interface),
// refreshes direct-host bypass IPs, notifies the tnet client of an underlying
// physical network change (resetting its scoped relay and node pools without
// blocking), and resets the active exit transport (keeping the selected exit
// node intact).
func (s *Session) NotifyNetworkChange() {
	sessionLogf(s.logw, "tun: notify network change")
	netiface.InvalidateNAT64()
	if eng := s.engine.Load(); eng != nil {
		eng.ResetDirectUDP()
		eng.RefreshDirectHosts()
	}
	if s.client != nil {
		s.client.NotifyNetworkChange()
	}
	if s.exitClient != nil {
		s.exitClient.Reset()
	}
	netiface.WarmNAT64()
}

// SetDefaultInterface updates the Darwin InterfaceBinder physical interface
// index (IP_BOUND_IF / IPV6_BOUND_IF). On an actual interface switch
// (Wi-Fi <-> Cellular), it delegates to NotifyNetworkChange to refresh direct
// host IPs, reset scoped relay/node pools, and reset the active exit transport
// (keeping the selected exit node intact).
func (s *Session) SetDefaultInterface(ifIndex uint32) {
	prev := s.binder.InterfaceIndex()
	s.binder.SetInterfaceIndex(ifIndex)
	willReset := prev != 0 && prev != ifIndex
	sessionLogf(s.logw, "tun: default interface %d -> %d reset=%t", prev, ifIndex, willReset)
	if willReset {
		s.NotifyNetworkChange()
		return
	}
	if ifIndex != 0 && prev != ifIndex {
		if eng := s.engine.Load(); eng != nil {
			// Re-seed direct STUN host IPs once a physical interface is bound
			// on initial Darwin startup before any previous interface existed.
			eng.RefreshDirectHosts()
		}
	}
}

// Status returns a live status snapshot of the running Session.
func (s *Session) Status() Status {
	eng := s.engine.Load()
	return Status{
		Node:   s.exitClient.SelectedNode().Name,
		Status: s.exitClient.Status(),
		Policy: eng.Policy().String(),
		Stats:  eng.Stats(),
	}
}

// SelectedExitNode returns the currently selected exit node name, or "".
func (s *Session) SelectedExitNode() string {
	return s.exitClient.SelectedNode().Name
}

// ExitStatus returns the current exit client status.
func (s *Session) ExitStatus() exit.Status {
	return s.exitClient.Status()
}

// RoutePolicy returns the canonical active exit routing policy string.
func (s *Session) RoutePolicy() string {
	if eng := s.engine.Load(); eng != nil {
		return eng.Policy().String()
	}
	return ""
}

// LogWriter returns the session's diagnostic log writer.
func (s *Session) LogWriter() io.Writer {
	return s.logw
}

// DialNode connects to <port> on the named room node via the session's tnet
// client: port 22 connects directly to the node's inner sshd, while other
// ports open a direct-tcpip stream to 127.0.0.1:<port>.
func (s *Session) DialNode(ctx context.Context, node string, port uint16) (net.Conn, error) {
	addr := net.JoinHostPort(exitdial.NormalizeTarget(node), strconv.Itoa(int(port)))
	conn, err := s.client.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("tun: %w", err)
	}
	return conn, nil
}

// Close idempotently stops the TUN engine, exit client, and tnet client
// without blocking on in-flight node dials.
func (s *Session) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		s.cancel()
		if s.memLogDone != nil {
			<-s.memLogDone
		}
		s.logMemStats(false)
		if s.restoreNAT64Lookup != nil {
			s.restoreNAT64Lookup()
		}
		if eng := s.engine.Load(); eng != nil {
			_ = eng.Close()
		}
		if s.exitClient != nil {
			_ = s.exitClient.Close()
		}
		if s.client != nil {
			_ = s.client.Close()
		}
	})
}

func logEnabled(w io.Writer) bool {
	if w == nil || w == io.Discard {
		return false
	}
	if ec, ok := w.(interface{ Enabled() bool }); ok {
		return ec.Enabled()
	}
	return true
}

func (s *Session) logMemStats(allowRelease bool) {
	shouldLog := logEnabled(s.logw)
	shouldCheckRelease := allowRelease && s.idleMemReleaseThreshold > 0
	if !shouldLog && !shouldCheckRelease {
		return
	}
	var ms runtime.MemStats
	s.readMemStats(&ms)
	if shouldCheckRelease && ms.HeapIdle > ms.HeapReleased && ms.HeapIdle-ms.HeapReleased > s.idleMemReleaseThreshold {
		s.freeOSMemory()
	}
	if !shouldLog {
		return
	}
	var stats tun.Stats
	if eng := s.engine.Load(); eng != nil {
		stats = eng.Stats()
	}
	const mib = 1024 * 1024
	sessionLogf(
		s.logw,
		"tun: mem heap_alloc=%.1fMiB heap_inuse=%.1fMiB heap_idle=%.1fMiB heap_released=%.1fMiB sys=%.1fMiB gc=%d goroutines=%d tcp=%d udp=%d fakeip=%d",
		float64(ms.HeapAlloc)/mib,
		float64(ms.HeapInuse)/mib,
		float64(ms.HeapIdle)/mib,
		float64(ms.HeapReleased)/mib,
		float64(ms.Sys)/mib,
		ms.NumGC,
		runtime.NumGoroutine(),
		stats.ActiveTCP,
		stats.ActiveUDP,
		stats.FakeIPAlloc,
	)
}

func sessionLogf(w io.Writer, format string, args ...any) {
	if !logEnabled(w) {
		return
	}
	_, _ = fmt.Fprintf(w, format+"\n", args...)
}
