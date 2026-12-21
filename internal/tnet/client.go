package tnet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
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
	Signer        ssh.Signer      // required; PublicKey must be ssh-ed25519
	HostKeyPin    string          // OpenSSH authorized_keys line; "" = accept-any (no persistence in Phase 1)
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
	relay         string
	signer        ssh.Signer
	hostKey       ssh.HostKeyCallback
	hostKeyPin    string
	socketControl func(network, address string, c syscall.RawConn) error
	resolver      func() *net.Resolver

	pool      *relayssh.RelayPool
	cache     link.CacheStore
	dialer    *exitdial.Dialer
	nodePool  *exitdial.NodePool
	logWriter *logfWriter

	ctx    context.Context
	cancel context.CancelFunc

	closeOnce sync.Once
	closeErr  error

	mu     sync.RWMutex
	closed bool
	status Status
	nodes  []Node

	// Unexported test seams; production defaults are wired in Open.
	roomInfoFn  func(ctx context.Context, cfg relayssh.RelayClientConfig) ([]byte, string, error)
	roomWatchFn func(ctx context.Context, cfg relayssh.RelayClientConfig, onLine func([]byte)) error
	nodeDialer  exitdial.NodeDialer
	dialExitFn  func(ctx context.Context, node exit.ExitNode) (exit.DialResult, error)
	nowFn       func() time.Time
}

// Open validates cfg without performing network I/O and returns a new Client
// owning a private relay pool and node dial pool.
func Open(ctx context.Context, cfg Config) (*Client, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	if cfg.Signer == nil {
		return nil, errors.New("tnet: signer is required")
	}
	pub := cfg.Signer.PublicKey()
	if pub == nil || pub.Type() != ssh.KeyAlgoED25519 {
		got := "<nil>"
		if pub != nil {
			got = pub.Type()
		}
		return nil, fmt.Errorf("tnet: signer public key must be %s, got %s", ssh.KeyAlgoED25519, got)
	}

	relay := strings.TrimSpace(cfg.Relay)
	if relay == "" {
		relay = defaultRelay
	}

	var (
		hostKey    ssh.HostKeyCallback
		hostKeyPin string
	)
	if trimmedPin := strings.TrimSpace(cfg.HostKeyPin); trimmedPin != "" {
		pinPub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(trimmedPin))
		if err != nil {
			return nil, fmt.Errorf("tnet: invalid host key pin: %w", err)
		}
		hostKey = ssh.FixedHostKey(pinPub)
		hostKeyPin = ssh.FingerprintSHA256(pinPub)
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
	dialer := exitdial.NewDialer(exitdial.DialerConfig{
		Relay:           relay,
		User:            defaultSSHUser,
		Signer:          cfg.Signer,
		RelayHostKey:    hostKey,
		RelayHostKeyPin: hostKeyPin,
		Cache:           cache,
		Pool:            pool,
		SocketControl:   cfg.SocketControl,
		Resolver:        resolverFn,
		ResolveDirect:   cfg.ResolveDirect,
		OnBypassIP:      cfg.OnBypassIP,
		Log:             logOut,
	})
	nodePool := exitdial.NewNodePool(exitdial.NodePoolConfig{
		Dialer: dialer,
	})

	rootCtx, cancel := context.WithCancel(context.Background())
	c := &Client{
		relay:         relay,
		signer:        cfg.Signer,
		hostKey:       hostKey,
		hostKeyPin:    hostKeyPin,
		socketControl: cfg.SocketControl,
		resolver:      resolverFn,
		pool:          pool,
		cache:         cache,
		dialer:        dialer,
		nodePool:      nodePool,
		logWriter:     lw,
		ctx:           rootCtx,
		cancel:        cancel,
		status: Status{
			Relay: relay,
			Room:  cfg.Room,
			Self:  cfg.DeviceName,
		},
		roomInfoFn:  relayssh.RoomInfoWithHostKey,
		roomWatchFn: relayssh.RoomWatch,
		nodeDialer:  dialer,
		dialExitFn:  dialer.DialExit,
		nowFn:       time.Now,
	}
	return c, nil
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
	return relayssh.RelayClientConfig{
		Relay:         c.relay,
		User:          defaultSSHUser,
		Target:        target,
		Port:          port,
		Signer:        c.signer,
		HostKey:       c.hostKey,
		HostKeyPin:    c.hostKeyPin,
		Pool:          c.pool,
		SocketControl: c.socketControl,
		Resolver:      c.directResolver(),
	}
}

// DialContext dials a "<node>.tunn[:port]" address over TCP using the client's
// cached node table (populated by Nodes or SetNodes). Port defaults to 22 when
// omitted. Non-".tunn" addresses are rejected without network I/O.
func (c *Client) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if c.ctx.Err() != nil {
		return nil, ErrClosed
	}
	switch network {
	case "tcp", "tcp4", "tcp6":
	default:
		return nil, fmt.Errorf("tnet: unsupported network %q", network)
	}
	node, port, err := parseTunnAddr(addr)
	if err != nil {
		return nil, err
	}
	return c.nodePool.DialNode(ctx, node, port)
}

// DialExit establishes an authenticated QUIC exit session to node using this
// client's scoped dialer and relay pool.
func (c *Client) DialExit(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
	if c.ctx.Err() != nil {
		return exit.DialResult{}, ErrClosed
	}
	dialCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	defer cancel()
	return c.dialExitFn(dialCtx, node)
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
	if c.ctx.Err() != nil {
		return nil, ErrClosed
	}
	reqCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	defer cancel()

	out, observedHostKey, err := c.roomInfoFn(reqCtx, c.relayClientConfig("", ""))
	if err != nil {
		return nil, err
	}
	payload, err := parseRoomInfo(out)
	if err != nil {
		return nil, err
	}
	c.applyRoomInfo(payload, observedHostKey)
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
	if c.ctx.Err() != nil {
		return ErrClosed
	}
	watchCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	defer stop()
	defer cancel()

	err := c.roomWatchFn(watchCtx, c.relayClientConfig("", ""), func(line []byte) {
		if payload, parseErr := parseRoomInfo(line); parseErr == nil {
			c.applyRoomInfo(payload, "")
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

// NotifyNetworkChange resets both the scoped relay pool and node dial pool so
// subsequent dials recover cleanly after a network switch or resume.
func (c *Client) NotifyNetworkChange() {
	c.pool.Reset()
	c.nodePool.Reset()
}

// Close cancels the client's root context, closes its node and relay pools,
// and flushes any buffered log output. Close is idempotent.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.cancel()
		c.nodePool.Close()
		c.mu.Unlock()
		c.closeErr = c.pool.Close()
	})
	if c.logWriter != nil {
		c.logWriter.Flush()
	}
	return c.closeErr
}

func (c *Client) applyRoomInfo(payload roomInfoPayload, observedHostKey string) {
	entries := toNodeEntries(payload.Nodes)
	now := c.nowFn()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.nodePool.UpdateNodes(entries)
	c.nodes = slices.Clone(payload.Nodes)
	if payload.Room != "" {
		c.status.Room = payload.Room
	}
	if payload.Self != "" {
		c.status.Self = payload.Self
	}
	if observedHostKey != "" {
		c.status.RelayHostKey = observedHostKey
	}
	c.status.NodeCount = len(payload.Nodes)
	c.status.LastSync = now
	c.mu.Unlock()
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
