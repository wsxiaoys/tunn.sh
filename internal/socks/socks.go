// Package socks wraps the unified loopback mixed proxy (exit.MixedServer) with
// a per-room exitdial.NodePool, an owned exit.Client, optional per-start RFC
// 1929 / HTTP Basic credentials, and origin-level Host-header rewrite state.
// It is the loopback entry point embedded clients (internal/tnet -> cmd/libtunn)
// hand browser traffic to.
package socks

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"tunn.sh/internal/device"
	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/naming"
)

const tokenBytes = 16

// nodeDialTimeout bounds a single .tunn node dial (transport setup + inner SSH
// handshake) and SSH channel open. Package var so tests can shorten it.
var nodeDialTimeout = exitdial.DefaultNodeDialTimeout

// errClosed is returned by Reset after Close: the server is gone, so there is
// nothing left to re-listen for.
var errClosed = errors.New("socks: server is closed")

// NodeEntry names one room node and pins its inner SSH host key.
type NodeEntry = exitdial.NodeEntry

// Dialer reaches one node's inner sshd.
type Dialer = exitdial.NodeDialer

// Config configures one loopback mixed SOCKS5/HTTP proxy backed by a room
// node pool and exit client.
type Config struct {
	Nodes []NodeEntry // the room's nodes
	Log   io.Writer   // diagnostics; nil discards

	// Dialer reaches a node's inner sshd. Required.
	Dialer Dialer

	// ExitClientConfig configures the owned exit.Client (3-mode dialers,
	// shared degraded-relay tracker, reset/degradation hooks).
	ExitClientConfig exit.ClientConfig

	// DirectHosts optionally specifies hostnames, literal IPs, or CIDRs (e.g.
	// the relay host and STUN hosts) that always route direct without entering
	// the exit tunnel. Hostnames are also asynchronously resolved into the
	// bypass IP set.
	DirectHosts []string

	// ResolveDirect optionally overrides DNS resolution used when seeding
	// DirectHosts into the bypass IP set.
	ResolveDirect func(ctx context.Context, host string) ([]netip.Addr, error)

	// DirectDial optionally overrides direct TCP dialing (intended for tests).
	DirectDial func(ctx context.Context, network, addr string) (net.Conn, error)

	// NoAuth disables SOCKS5 RFC 1929 and HTTP Proxy-Authorization checks on
	// the loopback listener. Zero value (false) enforces per-start random
	// credentials.
	NoAuth bool
}

// Server is a running loopback mixed SOCKS5/HTTP proxy backed by
// exit.MixedServer and exitdial.NodePool.
type Server struct {
	user       string
	pass       string
	nodePool   *exitdial.NodePool
	exitClient *exit.Client
	mixed      *exit.MixedServer

	initLn    net.Listener
	serveDone chan struct{}

	mu           sync.Mutex
	rewriteHosts map[string]struct{}

	directDialMu sync.RWMutex
	directDialFn func(ctx context.Context, network, addr string) (net.Conn, error)
}

// Start listens on 127.0.0.1:0, generates per-start credentials when !NoAuth,
// and serves the unified mixed proxy in the background. Close stops it.
func Start(cfg Config) (*Server, error) {
	var user, pass string
	if !cfg.NoAuth {
		var err error
		user, err = randToken()
		if err != nil {
			return nil, err
		}
		pass, err = randToken()
		if err != nil {
			return nil, err
		}
	}
	if cfg.Dialer == nil {
		return nil, errors.New("socks: dialer is required")
	}
	device.QuietStdLog()

	logw := cfg.Log
	if logw == nil {
		logw = io.Discard
	}
	exitCfg := cfg.ExitClientConfig
	if exitCfg.Log == nil {
		exitCfg.Log = logw
	}

	s := &Server{
		user: user,
		pass: pass,
		nodePool: exitdial.NewNodePool(exitdial.NodePoolConfig{
			Dialer:      cfg.Dialer,
			DialTimeout: func() time.Duration { return nodeDialTimeout },
		}),
		exitClient:   exit.NewClient(exitCfg),
		rewriteHosts: make(map[string]struct{}),
		directDialFn: cfg.DirectDial,
		serveDone:    make(chan struct{}),
	}

	mixed, err := exit.NewMixedServer(exit.MixedConfig{
		Addr:              "127.0.0.1:0",
		Client:            s.exitClient,
		DirectWhenNoExit:  true,
		DisableUDP:        true,
		Username:          user,
		Password:          pass,
		AcceptAnyAuth:     cfg.NoAuth,
		DialTunn:          s.dialTunn,
		ShouldRewriteTunn: s.shouldRewriteTunn,
		DirectHosts:       cfg.DirectHosts,
		ResolveDirect:     cfg.ResolveDirect,
		DirectDial:        s.dialDirect,
		Log:               logw,
		LogPrefix:         "tunn.sh: socks",
	})
	if err != nil {
		s.nodePool.Close()
		_ = s.exitClient.Close()
		return nil, err
	}
	ln, err := mixed.Listen()
	if err != nil {
		_ = mixed.Close()
		s.nodePool.Close()
		_ = s.exitClient.Close()
		return nil, err
	}
	s.mixed = mixed
	s.initLn = ln
	s.UpdateNodes(cfg.Nodes)

	go func() {
		defer close(s.serveDone)
		_ = mixed.Serve(ln)
	}()
	return s, nil
}

// Addr is the loopback address ("127.0.0.1:<port>") the browser is configured
// with. It changes only when a Reset could not reuse the previous port.
func (s *Server) Addr() string {
	if addr := s.mixed.Addr(); addr != nil {
		return addr.String()
	}
	return ""
}

// Username is this run's random SOCKS5 username (empty when NoAuth is true).
func (s *Server) Username() string { return s.user }

// Password is this run's random SOCKS5 password (empty when NoAuth is true).
func (s *Server) Password() string { return s.pass }

// UpdateNodes replaces the node map atomically. A node that is removed, or
// whose host key changed, has its pooled SSH client closed and any in-flight
// dial cancelled at once; a node that keeps its host key keeps its pool.
func (s *Server) UpdateNodes(nodes []NodeEntry) {
	s.nodePool.UpdateNodes(nodes)
	s.nodePool.SyncExit(s.exitClient)
}

// SetExit selects (or clears, when nodeName is empty) the exit node used for
// outbound public traffic.
func (s *Server) SetExit(ctx context.Context, nodeName string) (exit.Status, error) {
	if s.exitClient == nil {
		return exit.StatusIdle, errors.New("socks: exit client unavailable")
	}
	trimmed := strings.TrimSpace(nodeName)
	if trimmed == "" {
		return s.exitClient.Select(ctx, exit.ExitNode{})
	}
	entry, pub, ok := s.nodePool.Lookup(trimmed)
	if !ok {
		return s.exitClient.Status(), fmt.Errorf("socks: unknown exit node %q", trimmed)
	}
	if pub == nil || strings.TrimSpace(entry.HostKey) == "" {
		return s.exitClient.Status(), fmt.Errorf("socks: exit node %q has no pinned host key", entry.Name)
	}
	target := exit.ExitNode{
		Name:    entry.Name,
		HostKey: entry.HostKey,
	}
	return s.exitClient.SelectOrClear(ctx, target)
}

// SetExitRoute updates the exit routing policy used when an exit node is
// active (e.g. "", "all", "bypass:86", "only:86").
func (s *Server) SetExitRoute(raw string) (string, error) {
	return s.mixed.SetExitRoute(raw)
}

// ExitRoute returns the canonical exit routing policy string ("" for ModeAll).
func (s *Server) ExitRoute() string {
	return s.mixed.ExitRoute()
}

// SetRewriteHosts atomically replaces the set of <node>.tunn:<port> origins
// whose HTTP Host/Origin/Referer headers are rewritten to localhost, evicting
// any active *.tunn tunnels whose rewrite mode changed.
func (s *Server) SetRewriteHosts(origins []string) {
	next := make(map[string]struct{}, len(origins))
	for _, raw := range origins {
		if key := httprewrite.NormalizeOrigin(raw); key != "" {
			next[key] = struct{}{}
		}
	}
	s.mu.Lock()
	s.rewriteHosts = next
	s.mu.Unlock()
	s.mixed.RefreshTunnRewrite()
}

func rewriteOriginKey(host, port string) string {
	norm := httprewrite.NormalizeHost(host)
	if _, ok := naming.ParseTunnHost(norm); !ok {
		return ""
	}
	if port == "" {
		port = "80"
	}
	return norm + ":" + port
}

func (s *Server) shouldRewriteHost(host, port string) bool {
	key := rewriteOriginKey(host, port)
	if key == "" {
		return false
	}
	s.mu.Lock()
	_, ok := s.rewriteHosts[key]
	s.mu.Unlock()
	return ok
}

func (s *Server) shouldRewriteTunn(host string, port uint16) bool {
	return s.shouldRewriteHost(host, strconv.Itoa(int(port)))
}

// AddBypassIP adds ip to the server's always-direct bypass set.
func (s *Server) AddBypassIP(ip netip.Addr) {
	if s == nil || s.mixed == nil {
		return
	}
	s.mixed.AddBypassIP(ip)
}

// IsBypassIP reports whether ip is currently in the server's always-direct
// bypass set (via DirectHosts, AddBypassIP, or the active exit's RemoteIP).
func (s *Server) IsBypassIP(ip netip.Addr) bool {
	if s == nil || s.mixed == nil {
		return false
	}
	return s.mixed.IsBypassIP(ip)
}

// ResetExit closes any active exit QUIC session while preserving the selected
// exit node so the next outbound request redials cleanly over the new network.
func (s *Server) ResetExit() {
	if s.exitClient != nil {
		s.exitClient.Reset()
	}
}

// Reset drops every pooled SSH client, exit session, and active loopback
// connection, then re-binds the loopback listener.
func (s *Server) Reset() (string, error) {
	s.nodePool.Reset()
	if s.exitClient != nil {
		s.exitClient.Reset()
	}
	addr, err := s.mixed.Reset()
	if errors.Is(err, exit.ErrMixedServerClosed) {
		return "", errClosed
	}
	return addr, err
}

// Close closes the mixed proxy listener, active connections, node pool, and
// exit client.
func (s *Server) Close() error {
	err := s.mixed.Close()
	<-s.serveDone
	s.nodePool.Close()
	if s.exitClient != nil {
		_ = s.exitClient.Close()
	}
	return err
}

func (s *Server) dialTunn(ctx context.Context, node string, port uint16) (net.Conn, error) {
	conn, err := s.nodePool.DialNode(ctx, node, strconv.Itoa(int(port)))
	if err == nil {
		return conn, nil
	}
	code := exit.SOCKS5RepHostUnreachable
	var ne *exitdial.NodeError
	if errors.As(err, &ne) && ne.Kind == exitdial.NodeErrChannel {
		code = exit.SOCKS5RepConnectionRefused
	}
	return nil, &exit.SOCKS5ReplyError{Code: code, Err: err}
}

func (s *Server) dialDirect(ctx context.Context, network, addr string) (net.Conn, error) {
	s.directDialMu.RLock()
	fn := s.directDialFn
	s.directDialMu.RUnlock()
	if fn != nil {
		return fn(ctx, network, addr)
	}
	d := net.Dialer{Timeout: 15 * time.Second}
	return d.DialContext(ctx, network, addr)
}

func randToken() (string, error) {
	b := make([]byte, tokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
