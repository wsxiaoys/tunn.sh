package tnet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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

// Config configures a tnet Client.
type Config struct {
	Relay         string          // "" => "tunn.sh"
	Room          string          // recorded in Status only (no LAN/mDNS discovery in Phase 1)
	DeviceName    string          // recorded in Status only
	Signer        ssh.Signer      // optional when Dir or Store is set; PublicKey must be ssh-ed25519
	Dir           string          // directory storing state.json when Store is nil; persists only tnet-managed keys (ignored for persistence when Signer is supplied externally)
	Store         StateStore      // custom state persistence; overrides Dir when non-nil; persists only tnet-managed keys (ignored for persistence when Signer is supplied externally)
	HostKeyPin    string          // OpenSSH authorized_keys line; "" = accept-any (TOFU-persisted when Store/Dir set)
	Cache         link.CacheStore // nil => device.NewMemStore()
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

	mu            sync.RWMutex
	closed        bool
	paired        bool
	authGen       uint64
	pairCtx       context.Context
	pairCancel    context.CancelFunc
	proxies       map[*Proxy]struct{}
	relay         string
	signer        ssh.Signer
	privateKeyPEM string
	hostKey       ssh.HostKeyCallback
	hostKeyPin    string
	hostKeyLine   string
	dialer        *exitdial.Dialer
	nodePool      *exitdial.NodePool
	status        Status
	nodes         []Node

	// Unexported test seams; production defaults are wired in Open.
	roomInfoFn          func(ctx context.Context, cfg relayssh.RelayClientConfig) ([]byte, string, error)
	roomWatchFn         func(ctx context.Context, cfg relayssh.RelayClientConfig, onLine func([]byte)) error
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
		room          = cfg.Room
		deviceName    = cfg.DeviceName
	)

	if cfg.Signer != nil {
		if err := validateEd25519Signer(cfg.Signer); err != nil {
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
			parsedSigner, err := parseEd25519PrivateKeyPEM(st.PrivateKeyPEM)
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

	cache := cfg.Cache
	if cache == nil {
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
		roomWatchFn: relayssh.RoomWatch,
		nowFn:       time.Now,
	}
	dialer := c.newDialer(relay, signer, hostKey, hostKeyPin)
	c.dialer = dialer
	c.nodeDialer = dialer
	c.dialExitFn = dialer.DialExit
	c.dialExitPeerRelayFn = dialer.DialExitPeerRelay
	c.dialExitDirectFn = dialer.DialExitDirect
	c.nodePool = exitdial.NewNodePool(exitdial.NodePoolConfig{
		Dialer: dialer,
	})
	return c, nil
}

func (c *Client) newDialer(relay string, signer ssh.Signer, hostKey ssh.HostKeyCallback, hostKeyPin string) *exitdial.Dialer {
	return exitdial.NewDialer(exitdial.DialerConfig{
		Relay:           relay,
		User:            defaultSSHUser,
		Signer:          signer,
		RelayHostKey:    hostKey,
		RelayHostKeyPin: hostKeyPin,
		Cache:           c.cache,
		Pool:            c.pool,
		SocketControl:   c.socketControl,
		Resolver:        c.resolver,
		ResolveDirect:   c.resolveDirect,
		OnBypassIP:      c.onBypassIP,
		Log:             c.logOut,
	})
}

func (c *Client) directResolver() *net.Resolver {
	if c.resolver != nil {
		return c.resolver()
	}
	return nil
}

// newRelayClient is an unexported package-level test seam for constructing a
// link.RelayTransport from a RelayClientConfig.
var newRelayClient = func(cfg relayssh.RelayClientConfig) link.RelayTransport {
	return relayssh.NewRelayClient(cfg)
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
	if c.closed || c.ctx.Err() != nil {
		c.mu.RUnlock()
		return nil, ErrClosed
	}
	if !c.paired {
		c.mu.RUnlock()
		return nil, ErrNotPaired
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

// DialExit establishes an authenticated QUIC exit session to node using this
// client's scoped dialer and relay pool.
func (c *Client) DialExit(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
	c.mu.RLock()
	if c.closed || c.ctx.Err() != nil {
		c.mu.RUnlock()
		return exit.DialResult{}, ErrClosed
	}
	if !c.paired {
		c.mu.RUnlock()
		return exit.DialResult{}, ErrNotPaired
	}
	dialExitFn := c.dialExitFn
	c.mu.RUnlock()

	dialCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	defer cancel()
	return dialExitFn(dialCtx, node)
}

// DialExitPeerRelay establishes a peer-relay-only QUIC exit session to node
// using this client's scoped dialer and relay pool.
func (c *Client) DialExitPeerRelay(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
	c.mu.RLock()
	if c.closed || c.ctx.Err() != nil {
		c.mu.RUnlock()
		return exit.DialResult{}, ErrClosed
	}
	if !c.paired {
		c.mu.RUnlock()
		return exit.DialResult{}, ErrNotPaired
	}
	dialFn := c.dialExitPeerRelayFn
	c.mu.RUnlock()

	dialCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	defer cancel()
	return dialFn(dialCtx, node)
}

// DialExitDirect establishes a direct-only QUIC exit session to node using
// this client's scoped dialer and relay pool.
func (c *Client) DialExitDirect(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
	c.mu.RLock()
	if c.closed || c.ctx.Err() != nil {
		c.mu.RUnlock()
		return exit.DialResult{}, ErrClosed
	}
	if !c.paired {
		c.mu.RUnlock()
		return exit.DialResult{}, ErrNotPaired
	}
	dialFn := c.dialExitDirectFn
	c.mu.RUnlock()

	dialCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	defer cancel()
	return dialFn(dialCtx, node)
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
	if c.closed || c.ctx.Err() != nil {
		c.mu.RUnlock()
		return nil, ErrClosed
	}
	if !c.paired {
		c.mu.RUnlock()
		return nil, ErrNotPaired
	}
	gen := c.authGen
	roomInfoFn := c.roomInfoFn
	c.mu.RUnlock()

	reqCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	defer cancel()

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
	if c.closed || c.ctx.Err() != nil {
		c.mu.RUnlock()
		return ErrClosed
	}
	if !c.paired {
		c.mu.RUnlock()
		return ErrNotPaired
	}
	gen := c.authGen
	roomWatchFn := c.roomWatchFn
	c.mu.RUnlock()

	watchCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	defer cancel()

	err := roomWatchFn(watchCtx, c.relayClientConfig("", ""), func(line []byte) {
		if payload, parseErr := parseRoomInfo(line); parseErr == nil {
			c.applyRoomInfo(watchCtx, gen, payload, "")
		}
		if fn != nil {
			fn(line)
		}
	})
	if ctx.Err() != nil {
		return nil
	}
	if err != nil && c.ctx.Err() != nil {
		return ErrClosed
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

// RelayTransport returns a link.RelayTransport targeting target on port (the
// node's inner ssh port; "" means 22) that rides this client's scoped relay
// pool.
func (c *Client) RelayTransport(target, port string) link.RelayTransport {
	return newRelayClient(c.relayClientConfig(target, port))
}

// RelayPool returns this client's private relay connection pool.
//
// This is an internal-only seam for cmd/libtunn's roominfo/relayExec migration;
// Phase 2's public promotion drops it.
func (c *Client) RelayPool() *relayssh.RelayPool {
	return c.pool
}

// NotifyNetworkChange resets the scoped relay pool, node dial pool, active
// proxy exit sessions, and degraded exit IP / peer-relay tracking so
// subsequent dials recover cleanly after a network switch or resume.
func (c *Client) NotifyNetworkChange() {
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
	}
}

// MarkPeerRelayDegraded marks relayName as degraded for node on the client's
// exit dialer.
func (c *Client) MarkPeerRelayDegraded(node exit.ExitNode, relayName string) {
	c.mu.RLock()
	d := c.dialer
	c.mu.RUnlock()
	if d != nil {
		d.MarkPeerRelayDegraded(node, relayName)
	}
}

// Close cancels the client's root context, closes its node and relay pools,
// and flushes any buffered log output. Close is idempotent.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.cancel()
		pairCancel := c.pairCancel
		c.pairCancel = nil
		c.pairCtx = nil
		proxies := c.takeProxiesLocked()
		np := c.nodePool
		c.mu.Unlock()
		if pairCancel != nil {
			pairCancel()
		}
		for _, p := range proxies {
			_ = p.Close()
		}
		if np != nil {
			np.Close()
		}
		c.closeErr = c.pool.Close()
	})
	if c.logWriter != nil {
		c.logWriter.Flush()
	}
	return c.closeErr
}

func (c *Client) takeProxiesLocked() []*Proxy {
	if len(c.proxies) == 0 {
		return nil
	}
	out := make([]*Proxy, 0, len(c.proxies))
	for p := range c.proxies {
		out = append(out, p)
	}
	clear(c.proxies)
	return out
}

func (c *Client) applyRoomInfo(ctx context.Context, gen uint64, payload roomInfoPayload, observedHostKey string) {
	entries := toNodeEntries(payload.Nodes)
	now := c.nowFn()

	var (
		oldNodePool  *exitdial.NodePool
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

	if c.store != nil && !c.explicitHostKeyPin && c.hostKey == nil && strings.TrimSpace(observedHostKey) != "" {
		if cb, fp, line, err := parseHostKeyPin(observedHostKey); err == nil && cb != nil {
			c.hostKey = cb
			c.hostKeyPin = fp
			c.hostKeyLine = line

			d := c.newDialer(c.relay, c.signer, c.hostKey, c.hostKeyPin)
			c.dialer = d
			c.nodeDialer = d
			c.dialExitFn = d.DialExit
			c.dialExitPeerRelayFn = d.DialExitPeerRelay
			c.dialExitDirectFn = d.DialExitDirect
			oldNodePool = c.nodePool
			c.nodePool = exitdial.NewNodePool(exitdial.NodePoolConfig{Dialer: d})

			if c.privateKeyPEM != "" {
				needTOFUSave = true
			}
		}
	}

	c.nodePool.UpdateNodes(entries)
	c.nodes = slices.Clone(payload.Nodes)
	c.status.NodeCount = len(payload.Nodes)
	c.status.LastSync = now
	c.mu.Unlock()

	if oldNodePool != nil {
		oldNodePool.Close()
	}
	if needTOFUSave {
		c.persistTOFUState(ctx, gen)
	}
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
