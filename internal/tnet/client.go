package tnet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device"
	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/netiface"
)

const (
	defaultRelay   = "tunn.sh"
	defaultSSHUser = "tunn"
)

var (
	// ErrNonTunnAddress is returned by DialContext when the target host does
	// not end in ".tunn".
	ErrNonTunnAddress = errors.New("tnet: non-.tunn address is not supported")

	// ErrClosed is returned when an operation is attempted on a closed Client.
	ErrClosed = errors.New("tnet: client closed")
)

// CacheStore persists opaque per-namespace blobs (e.g. "nat", "peers",
// "ticket"). A nil CacheStore defaults to an in-memory store.
type CacheStore interface {
	Load(namespace string) ([]byte, error)
	Update(namespace string, fn func(cur []byte) ([]byte, error)) error
}

var (
	_ link.CacheStore = (CacheStore)(nil)
	_ CacheStore      = (link.CacheStore)(nil)
)

// Config configures a tnet Client.
type Config struct {
	Relay         string     // "" => "tunn.sh"
	Room          string     // recorded in Status only (no LAN/mDNS discovery in Phase 1)
	DeviceName    string     // recorded in Status only
	Signer        ssh.Signer // optional when Dir or Store is set; PublicKey must be ssh-ed25519 or ecdsa-sha2-nistp256
	Dir           string     // directory storing state.json when Store is nil; persists only tnet-managed keys (ignored for persistence when Signer is supplied externally)
	Store         StateStore // custom state persistence; overrides Dir when non-nil; persists only tnet-managed keys (ignored for persistence when Signer is supplied externally)
	HostKeyPin    string     // OpenSSH authorized_keys line; "" = accept-any (TOFU-persisted when Store/Dir set)
	Cache         CacheStore // nil => in-memory store
	SocketControl func(network, address string, c syscall.RawConn) error
	Resolver      func() *net.Resolver // lazy, same shape as exitdial.DialerConfig.Resolver
	ResolveDirect func(ctx context.Context, host string) (netip.Addr, error)
	OnBypassIP    func(ip netip.Addr)
	Logf          func(format string, args ...any) // nil => discard
}

// Node describes one reachable room node. Its JSON tags mirror
// internal/server's infoNode wire shape.
type Node struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Platform   string `json:"platform,omitempty"`
	Note       string `json:"note"`
	HostKey    string `json:"host_key,omitempty"`
	NAT        string `json:"nat,omitempty"`
	Shell      string `json:"shell,omitempty"`
	Restricted bool   `json:"restricted,omitempty"`
	Relay      bool   `json:"relay,omitempty"`
}

// Status is a point-in-time snapshot of the client's room metadata and last
// observed relay host key.
type Status struct {
	Relay        string
	Room         string
	Self         string
	RelayHostKey string
	NodeCount    int
	LastSync     time.Time
}

// Client is an embeddable tunn.sh client with its own scoped relay connection
// pool and node dial pool.
type Client struct {
	socketControl      func(network, address string, c syscall.RawConn) error
	resolver           func() *net.Resolver
	resolveDirect      func(ctx context.Context, host string) (netip.Addr, error)
	onBypassIP         func(ip netip.Addr)
	store              StateStore
	explicitRelay      bool
	explicitHostKeyPin bool

	pool      *relayssh.RelayPool
	cache     link.CacheStore
	logOut    io.Writer
	logWriter *logfWriter

	ctx    context.Context
	cancel context.CancelFunc

	closeOnce sync.Once
	closeErr  error

	// storeMu serializes all StateStore Save/Delete operations and the
	// accompanying state transitions. Lock order: always acquire storeMu
	// outside mu; never hold mu while performing store I/O.
	storeMu sync.Mutex

	mu             sync.RWMutex
	closed         bool
	paired         bool
	authGen        uint64
	activePair     *pairOp
	pairCtx        context.Context
	pairCancel     context.CancelFunc
	proxies        map[*Proxy]struct{}
	bypassIPs      map[netip.Addr]struct{}
	relay          string
	signer         ssh.Signer
	privateKeyPEM  string
	hostKey        ssh.HostKeyCallback
	hostKeyPin     string
	hostKeyLine    string
	degradedRelays *exitdial.DegradedRelayTracker
	dialer         *exitdial.Dialer
	nodePool       *exitdial.NodePool
	status         Status
	nodes          []Node

	// Unexported test seams; production defaults are wired in Open.
	roomInfoFn          func(ctx context.Context, cfg relayssh.RelayClientConfig) ([]byte, string, error)
	roomWatchFn         func(ctx context.Context, cfg relayssh.RelayClientConfig, onLine func([]byte, string)) error
	nodeDialer          exitdial.NodeDialer
	dialExitFn          func(ctx context.Context, node exit.ExitNode) (exit.DialResult, error)
	dialExitPeerRelayFn func(ctx context.Context, node exit.ExitNode) (exit.DialResult, error)
	dialExitDirectFn    func(ctx context.Context, node exit.ExitNode) (exit.DialResult, error)
	nowFn               func() time.Time
}

// Open validates cfg without performing network I/O and returns a new Client
// owning a private relay pool and node dial pool.
func Open(ctx context.Context, cfg Config) (*Client, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	store := cfg.Store
	if store == nil && strings.TrimSpace(cfg.Dir) != "" {
		store = &dirStore{dir: cfg.Dir}
	}
	if cfg.Signer == nil && store == nil {
		return nil, errors.New("tnet: signer, dir, or store is required")
	}

	var (
		hostKey            ssh.HostKeyCallback
		hostKeyPin         string
		hostKeyLine        string
		explicitHostKeyPin bool
	)
	if trimmedPin := strings.TrimSpace(cfg.HostKeyPin); trimmedPin != "" {
		var err error
		hostKey, hostKeyPin, hostKeyLine, err = parseHostKeyPin(trimmedPin)
		if err != nil {
			return nil, err
		}
		explicitHostKeyPin = true
	}

	var (
		signer        ssh.Signer
		privateKeyPEM string
		paired        bool
		relay         = strings.TrimSpace(cfg.Relay)
		explicitRelay = relay != ""
		room          = cfg.Room
		deviceName    = cfg.DeviceName
	)

	if cfg.Signer != nil {
		if err := validateSigner(cfg.Signer); err != nil {
			return nil, err
		}
		signer = cfg.Signer
		paired = true
	} else {
		loadCtx := ctx
		if loadCtx == nil {
			loadCtx = context.Background()
		}
		data, err := store.Load(loadCtx)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("tnet: load state: %w", err)
		}
		if err == nil && len(bytes.TrimSpace(data)) > 0 {
			st, err := unmarshalPersistedState(data)
			if err != nil {
				return nil, err
			}
			parsedSigner, err := parsePrivateKeyPEM(st.PrivateKeyPEM)
			if err != nil {
				return nil, err
			}
			signer = parsedSigner
			privateKeyPEM = st.PrivateKeyPEM
			paired = true
			storedRelay := strings.TrimSpace(st.Relay)
			if relay == "" {
				relay = storedRelay
			}
			if room == "" {
				room = st.Room
			}
			if deviceName == "" {
				deviceName = st.DeviceName
			}
			effectiveRelay := relay
			if effectiveRelay == "" {
				effectiveRelay = defaultRelay
			}
			if !explicitHostKeyPin && strings.TrimSpace(st.HostKeyPin) != "" && (storedRelay == "" || storedRelay == effectiveRelay) {
				hostKey, hostKeyPin, hostKeyLine, err = parseHostKeyPin(st.HostKeyPin)
				if err != nil {
					return nil, err
				}
			}
		}
	}

	if relay == "" {
		relay = defaultRelay
	}

	var cache link.CacheStore
	if cfg.Cache != nil {
		cache = cfg.Cache
	} else {
		cache = device.NewMemStore()
	}

	var (
		logOut io.Writer = io.Discard
		lw     *logfWriter
	)
	if cfg.Logf != nil {
		lw = &logfWriter{logf: cfg.Logf}
		logOut = lw
	}

	var resolverFn func() *net.Resolver
	if cfg.Resolver != nil {
		r := cfg.Resolver
		resolverFn = func() *net.Resolver { return r() }
	}

	pool := &relayssh.RelayPool{}
	rootCtx, cancel := context.WithCancel(context.Background())
	var (
		pairCtx    context.Context
		pairCancel context.CancelFunc
	)
	if paired {
		pairCtx, pairCancel = context.WithCancel(rootCtx)
	}
	c := &Client{
		socketControl:      cfg.SocketControl,
		resolver:           resolverFn,
		resolveDirect:      cfg.ResolveDirect,
		onBypassIP:         cfg.OnBypassIP,
		store:              store,
		explicitRelay:      explicitRelay,
		explicitHostKeyPin: explicitHostKeyPin,
		pool:               pool,
		cache:              cache,
		logOut:             logOut,
		logWriter:          lw,
		ctx:                rootCtx,
		cancel:             cancel,
		paired:             paired,
		pairCtx:            pairCtx,
		pairCancel:         pairCancel,
		proxies:            make(map[*Proxy]struct{}),
		bypassIPs:          make(map[netip.Addr]struct{}),
		degradedRelays:     exitdial.NewDegradedRelayTracker(0),
		relay:              relay,
		signer:             signer,
		privateKeyPEM:      privateKeyPEM,
		hostKey:            hostKey,
		hostKeyPin:         hostKeyPin,
		hostKeyLine:        hostKeyLine,
		status: Status{
			Relay: relay,
			Room:  room,
			Self:  deviceName,
		},
		roomInfoFn:  relayssh.RoomInfoWithHostKey,
		roomWatchFn: relayssh.RoomWatchWithHostKey,
		nowFn:       time.Now,
	}
	c.rebuildDialerLocked()
	c.nodePool = exitdial.NewNodePool(exitdial.NodePoolConfig{Dialer: &clientNodeDialer{c: c}})
	return c, nil
}

func (c *Client) rebuildDialerLocked() {
	d := exitdial.NewDialer(exitdial.DialerConfig{
		Relay:           c.relay,
		User:            defaultSSHUser,
		Signer:          c.signer,
		RelayHostKey:    c.hostKey,
		RelayHostKeyPin: c.hostKeyPin,
		Cache:           c.cache,
		Pool:            c.pool,
		SocketControl:   c.socketControl,
		Resolver:        c.resolver,
		ResolveDirect:   c.resolveDirect,
		OnBypassIP:      c.handleBypassIP,
		DegradedRelays:  c.degradedRelays,
		Log:             c.logOut,
	})
	c.dialer = d
	c.nodeDialer = d
	c.dialExitFn = d.DialExit
	c.dialExitPeerRelayFn = d.DialExitPeerRelay
	c.dialExitDirectFn = d.DialExitDirect
}

func (c *Client) checkPairedLocked() error {
	if c.closed || c.ctx.Err() != nil {
		return ErrClosed
	}
	if !c.paired {
		return ErrNotPaired
	}
	return nil
}

func (c *Client) pairedContext(ctx, pairCtx context.Context) (context.Context, func()) {
	opCtx, cancel := context.WithCancel(ctx)
	stopRoot := context.AfterFunc(c.ctx, cancel)
	stopPair := func() bool { return false }
	if pairCtx != nil {
		stopPair = context.AfterFunc(pairCtx, cancel)
	}
	return opCtx, func() {
		cancel()
		stopPair()
		stopRoot()
	}
}

func (c *Client) handleBypassIP(ip netip.Addr) {
	if c.onBypassIP != nil {
		c.onBypassIP(ip)
	}
	if !ip.IsValid() || ip.Zone() != "" {
		return
	}
	u := ip.Unmap()
	c.mu.Lock()
	if c.bypassIPs == nil {
		c.bypassIPs = make(map[netip.Addr]struct{})
	}
	c.bypassIPs[u] = struct{}{}
	proxies := make([]*Proxy, 0, len(c.proxies))
	for p := range c.proxies {
		proxies = append(proxies, p)
	}
	c.mu.Unlock()
	for _, p := range proxies {
		p.addBypassIP(u)
	}
}

func (c *Client) directResolver() *net.Resolver {
	if c.resolver != nil {
		return c.resolver()
	}
	return nil
}

// relayClientConfig builds a RelayClientConfig targeting target on port (the
// node's inner ssh port; "" means 22) over this client's scoped relay pool.
func (c *Client) relayClientConfig(target, port string) relayssh.RelayClientConfig {
	c.mu.RLock()
	relay := c.relay
	signer := c.signer
	hostKey := c.hostKey
	hostKeyPin := c.hostKeyPin
	c.mu.RUnlock()
	return relayssh.RelayClientConfig{
		Relay:         relay,
		User:          defaultSSHUser,
		Target:        target,
		Port:          port,
		Signer:        signer,
		HostKey:       hostKey,
		HostKeyPin:    hostKeyPin,
		Pool:          c.pool,
		SocketControl: c.socketControl,
		Resolver:      c.directResolver(),
	}
}

// DialContext dials a "<node>.tunn[:port]" address over TCP using the client's
// cached node table (populated by Nodes or SetNodes). Port defaults to 22 when
// omitted. Non-".tunn" addresses are rejected without network I/O.
func (c *Client) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	c.mu.RLock()
	if err := c.checkPairedLocked(); err != nil {
		c.mu.RUnlock()
		return nil, err
	}
	nodePool := c.nodePool
	c.mu.RUnlock()

	switch network {
	case "tcp", "tcp4", "tcp6":
	default:
		return nil, fmt.Errorf("tnet: unsupported network %q", network)
	}
	node, port, err := parseTunnAddr(addr)
	if err != nil {
		return nil, err
	}
	return nodePool.DialNode(ctx, node, port)
}

// HTTPClient returns an *http.Client whose transport dials ".tunn" targets
// through this client, with default TLS verification and no proxy.
func (c *Client) HTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext:           c.DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		},
	}
}

// Nodes queries the relay (`info --json`) over the client's scoped relay pool,
// updates Status and the local node table, and returns the parsed nodes.
func (c *Client) Nodes(ctx context.Context) ([]Node, error) {
	c.mu.RLock()
	if err := c.checkPairedLocked(); err != nil {
		c.mu.RUnlock()
		return nil, err
	}
	gen := c.authGen
	pairCtx := c.pairCtx
	roomInfoFn := c.roomInfoFn
	c.mu.RUnlock()

	reqCtx, cleanup := c.pairedContext(ctx, pairCtx)
	defer cleanup()

	out, observedHostKey, err := roomInfoFn(reqCtx, c.relayClientConfig("", ""))
	if err != nil {
		return nil, err
	}
	payload, err := parseRoomInfo(out)
	if err != nil {
		return nil, err
	}
	c.applyRoomInfo(reqCtx, gen, payload, observedHostKey)
	return slices.Clone(payload.Nodes), nil
}

// SetNodes replaces the client's local node table without contacting the relay
// and updates Status.NodeCount.
func (c *Client) SetNodes(nodes []Node) {
	entries := toNodeEntries(nodes)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.nodePool.UpdateNodes(entries)
	c.nodes = slices.Clone(nodes)
	c.status.NodeCount = len(nodes)
	c.mu.Unlock()
}

// WatchNodes streams `info --json --watch` lines from the relay over the
// client's scoped relay pool. Every line is forwarded verbatim to fn and
// best-effort parsed into the local node table and Status. WatchNodes returns
// nil when ctx is canceled, or the stream error otherwise.
func (c *Client) WatchNodes(ctx context.Context, fn func([]byte)) error {
	c.mu.RLock()
	if err := c.checkPairedLocked(); err != nil {
		c.mu.RUnlock()
		return err
	}
	gen := c.authGen
	pairCtx := c.pairCtx
	roomWatchFn := c.roomWatchFn
	c.mu.RUnlock()

	watchCtx, cleanup := c.pairedContext(ctx, pairCtx)
	defer cleanup()

	err := roomWatchFn(watchCtx, c.relayClientConfig("", ""), func(line []byte, observedHostKey string) {
		if pairCtx != nil && pairCtx.Err() != nil {
			return
		}
		if payload, parseErr := parseRoomInfo(line); parseErr == nil {
			c.applyRoomInfo(watchCtx, gen, payload, observedHostKey)
		} else if strings.TrimSpace(observedHostKey) != "" {
			c.observeRelayHostKey(watchCtx, gen, observedHostKey)
		}
		if fn != nil {
			if pairCtx != nil && pairCtx.Err() != nil {
				return
			}
			fn(line)
		}
	})
	if ctx.Err() != nil {
		return nil
	}
	if c.ctx.Err() != nil {
		return ErrClosed
	}
	if pairCtx != nil && pairCtx.Err() != nil {
		c.mu.RLock()
		paired := c.paired
		c.mu.RUnlock()
		if !paired {
			return ErrNotPaired
		}
	}
	return err
}

// Status returns the last recorded room/relay status snapshot.
func (c *Client) Status() Status {
	c.mu.RLock()
	st := c.status
	c.mu.RUnlock()
	return st
}

// NotifyNetworkChange resets the scoped relay pool, node dial pool, active
// proxy exit sessions, and degraded exit IP / peer-relay tracking so
// subsequent dials recover cleanly after a network switch or resume.
func (c *Client) NotifyNetworkChange() {
	netiface.InvalidateNAT64()
	c.pool.Reset()
	c.mu.RLock()
	np := c.nodePool
	d := c.dialer
	proxies := make([]*Proxy, 0, len(c.proxies))
	for p := range c.proxies {
		proxies = append(proxies, p)
	}
	c.mu.RUnlock()
	if np != nil {
		np.Reset()
	}
	if d != nil {
		d.ClearDegraded()
	} else {
		c.degradedRelays.Clear()
	}
	for _, p := range proxies {
		p.resetExit()
	}
}

// ClearExitDegraded clears tracked degraded direct IPs and peer relays on the
// client's exit dialer.
func (c *Client) ClearExitDegraded() {
	c.mu.RLock()
	d := c.dialer
	c.mu.RUnlock()
	if d != nil {
		d.ClearDegraded()
	} else {
		c.degradedRelays.Clear()
	}
}

// Close cancels the client's root context, closes its node and relay pools,
// and flushes any buffered log output. Close is idempotent.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.cancel()
		td := c.takeSessionTeardownLocked(nil)
		td.activePairCancel = c.takeActivePairCancelLocked()
		c.mu.Unlock()
		td.run()
		c.closeErr = c.pool.Close()
	})
	if c.logWriter != nil {
		c.logWriter.Flush()
	}
	return c.closeErr
}

type sessionTeardown struct {
	activePairCancel, pairCancel context.CancelFunc
	proxies                      []*Proxy
	nodePool                     *exitdial.NodePool
	relayPool                    *relayssh.RelayPool
}

func (td sessionTeardown) run() {
	if td.activePairCancel != nil {
		td.activePairCancel()
	}
	if td.pairCancel != nil {
		td.pairCancel()
	}
	for _, p := range td.proxies {
		_ = p.Close()
	}
	if td.relayPool != nil {
		td.relayPool.Reset()
	}
	if td.nodePool != nil {
		td.nodePool.Close()
	}
}

func (c *Client) takeSessionTeardownLocked(relayPool *relayssh.RelayPool) sessionTeardown {
	td := sessionTeardown{
		pairCancel: c.pairCancel,
		proxies:    slices.Collect(maps.Keys(c.proxies)),
		nodePool:   c.nodePool,
		relayPool:  relayPool,
	}
	clear(c.proxies)
	c.pairCancel = nil
	c.pairCtx = nil
	return td
}

func (c *Client) takeActivePairCancelLocked() context.CancelFunc {
	if c.activePair == nil {
		return nil
	}
	cancel := c.activePair.cancel
	c.activePair = nil
	return cancel
}

func (c *Client) applyRoomInfo(ctx context.Context, gen uint64, payload roomInfoPayload, observedHostKey string) {
	entries := toNodeEntries(payload.Nodes)
	now := c.nowFn()

	var (
		resetPool    *exitdial.NodePool
		needTOFUSave bool
	)

	c.mu.Lock()
	if c.closed || !c.paired || c.authGen != gen {
		c.mu.Unlock()
		return
	}

	if payload.Room != "" {
		c.status.Room = payload.Room
	}
	if payload.Self != "" {
		c.status.Self = payload.Self
	}
	if observedHostKey != "" {
		c.status.RelayHostKey = observedHostKey
	}

	resetPool, needTOFUSave = c.pinTOFUHostKeyLocked(observedHostKey)

	c.nodePool.UpdateNodes(entries)
	c.nodes = slices.Clone(payload.Nodes)
	c.status.NodeCount = len(payload.Nodes)
	c.status.LastSync = now
	c.mu.Unlock()

	if resetPool != nil {
		resetPool.Reset()
	}
	if needTOFUSave {
		c.persistTOFUState(ctx, gen)
	}
}

func (c *Client) observeRelayHostKey(ctx context.Context, gen uint64, observedHostKey string) {
	trimmed := strings.TrimSpace(observedHostKey)
	if trimmed == "" {
		return
	}
	c.mu.Lock()
	if c.closed || !c.paired || c.authGen != gen {
		c.mu.Unlock()
		return
	}
	c.status.RelayHostKey = observedHostKey
	resetPool, needTOFUSave := c.pinTOFUHostKeyLocked(observedHostKey)
	c.mu.Unlock()

	if resetPool != nil {
		resetPool.Reset()
	}
	if needTOFUSave {
		c.persistTOFUState(ctx, gen)
	}
}

func (c *Client) pinTOFUHostKeyLocked(observedHostKey string) (resetPool *exitdial.NodePool, needTOFUSave bool) {
	if c.explicitHostKeyPin || c.hostKey != nil || strings.TrimSpace(observedHostKey) == "" {
		return nil, false
	}
	cb, fp, line, err := parseHostKeyPin(observedHostKey)
	if err != nil || cb == nil {
		return nil, false
	}
	c.hostKey = cb
	c.hostKeyPin = fp
	c.hostKeyLine = line

	c.rebuildDialerLocked()
	resetPool = c.nodePool

	if c.store != nil && c.privateKeyPEM != "" {
		needTOFUSave = true
	}
	return resetPool, needTOFUSave
}

func (c *Client) persistTOFUState(ctx context.Context, gen uint64) {
	c.storeMu.Lock()
	defer c.storeMu.Unlock()

	c.mu.RLock()
	if c.closed || !c.paired || c.authGen != gen || c.privateKeyPEM == "" || c.hostKeyLine == "" {
		c.mu.RUnlock()
		return
	}
	st := persistedState{
		PrivateKeyPEM: c.privateKeyPEM,
		Relay:         c.relay,
		Room:          c.status.Room,
		DeviceName:    c.status.Self,
		HostKeyPin:    c.hostKeyLine,
	}
	c.mu.RUnlock()

	data, err := marshalPersistedState(st)
	if err != nil {
		_, _ = fmt.Fprintf(c.logOut, "tnet: marshal TOFU state: %v\n", err)
		return
	}
	saveCtx := ctx
	if saveCtx == nil {
		saveCtx = c.ctx
	}
	if err := c.store.Save(saveCtx, data); err != nil {
		_, _ = fmt.Fprintf(c.logOut, "tnet: persist TOFU host key pin: %v\n", err)
	}
}

func toNodeEntries(nodes []Node) []exitdial.NodeEntry {
	entries := make([]exitdial.NodeEntry, len(nodes))
	for i, n := range nodes {
		entries[i] = exitdial.NodeEntry{
			Name:    n.Name,
			HostKey: n.HostKey,
		}
	}
	return entries
}
