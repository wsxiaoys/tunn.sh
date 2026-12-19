// Package socks is an in-process SOCKS5 (RFC 1928) proxy with mandatory
// username/password authentication (RFC 1929). It is the loopback entry point
// the embedded app's WKWebView hands its traffic to: a request whose target
// host ends in ".tunn" (http://laptop.tunn:8080) is routed to the named node's
// 127.0.0.1:<port>, and every other request is passed straight through to the
// internet.
//
// The node leg is one pooled SSH client per node, dialed with `tunn dial`'s
// in-process engine (internal/x/link/dial), so a browser request gets the same LAN
// direct / WAN QUIC punching / peer-relay / relay fallback path the CLI has.
// A pooled connection that has gone stale is evicted and redialed
// transparently, and the 127.0.0.1 listener is re-established on a foreground
// resume — which is what lets a mobile app resume a browser session after
// being backgrounded (iOS reclaims a suspended process's listening sockets).
//
// The listener is loopback-only and every session must complete RFC 1929 auth
// with a per-start random username and password, so another local process
// cannot ride it into the room.
package socks

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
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

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/naming"
	"tunn.sh/internal/x/link"
)

// SOCKS5 constants (RFC 1928 §3, RFC 1929 §2).
const (
	socksVersion = 0x05
	authVersion  = 0x01
	cmdConnect   = 0x01

	methodNoAuth   = 0x00
	methodUserPass = 0x02
	methodNone     = 0xff

	atypIPv4   = 0x01
	atypDomain = 0x03
	atypIPv6   = 0x04

	repSuccess              = 0x00
	repGeneralFailure       = 0x01
	repConnectionNotAllowed = 0x02
	repNetworkUnreachable   = 0x03
	repHostUnreachable      = 0x04
	repConnectionRefused    = 0x05
	repTTLExpired           = 0x06
	repCommandNotSupported  = 0x07
	repAddrNotSupported     = 0x08
)

const (
	// tokenBytes is the entropy of the per-start SOCKS5 credentials.
	tokenBytes = 16
	// handshakeTimeout bounds the SOCKS5 greeting/auth/request exchange, so a
	// client that connects and stalls cannot pin a goroutine forever.
	handshakeTimeout = 30 * time.Second
	// directDialTimeout bounds a passthrough (non-.tunn) dial.
	directDialTimeout = 15 * time.Second
)

// nodeDialTimeout bounds a single .tunn node dial (transport setup + inner SSH
// handshake). The dial runs while nodeState.mu is held so a burst of requests
// opens at most one pooled SSH client per node; bounding it prevents a
// black-holed network path from wedging every subsequent request for that node
// as well as UpdateNodes/Close. Package var so tests can shorten it.
var nodeDialTimeout = 15 * time.Second

// errClosed is returned by Reset after Close: the server is gone, so there is
// nothing left to re-listen for.
var errClosed = errors.New("socks: server is closed")

// NodeEntry names one room node and pins its inner SSH host key (an
// authorized_keys line). HostKey is required: a node without a pinned key is
// not routed, since the relay's answer alone must not decide who the node is.
type NodeEntry struct {
	Name    string `json:"name"`
	HostKey string `json:"host_key"`
}

// Dialer reaches one node's inner sshd. Dial returns a connected SSH client
// plus a release func that tears down the dialer's own machinery (the
// `tunn dial` run feeding the client); closing the client alone would leave
// that run alive.
//
// It is a seam: production uses the `tunn dial` engine, while a test injects a
// fake so the package's behaviour can be exercised with no relay and no
// network.
type Dialer interface {
	Dial(ctx context.Context, node string, hostKey ssh.PublicKey) (client *ssh.Client, release func(), err error)
}

// Config configures one SOCKS5 proxy.
type Config struct {
	Relay           string              // relay ssh host (or host:port): "tunn.sh"
	User            string              // ssh user for the relay and the nodes' inner sshd ("" => "tunn")
	Signer          ssh.Signer          // the app's key
	RelayHostKey    ssh.HostKeyCallback // relay host-key pin; nil accepts any (the app must pin)
	RelayHostKeyPin string              // canonical relay host-key pin identity for RelayPool keying
	Nodes           []NodeEntry         // the room's nodes
	Log             io.Writer           // diagnostics; nil discards
	Cache           link.CacheStore     // optional peer/ticket cache store; nil falls back to a fresh in-memory store

	// Dialer overrides how a node's inner sshd is reached. Nil selects the
	// production dialer (the in-process `tunn dial` engine); see Dialer.
	Dialer Dialer

	// ExitDial overrides how an exit node QUIC session is established. Nil
	// selects the production exit dialer (dial.DialExitQUIC + exit.DialSession)
	// when Signer is non-nil.
	ExitDial exit.DialFunc
}

// Server is a running SOCKS5 proxy. Start listens on 127.0.0.1:0. The address
// is stable across a Reset when the old port is free, and Reset returns the new
// address when it is not, so the caller can hand the address to a browser and
// re-point it after a foreground resume.
type Server struct {
	// lnMu guards ln: Reset swaps the listener (a suspended app's socket is
	// reclaimed), while Addr and Close read it.
	lnMu sync.Mutex
	ln   net.Listener

	user       string
	pass       string
	dialer     Dialer
	exitClient *exit.Client
	exitRouter *exitroute.Router
	directDial func(network, address string, timeout time.Duration) (net.Conn, error)

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	logMu sync.Mutex
	log   io.Writer

	mu           sync.Mutex
	nodes        map[string]*nodeState
	conns        map[net.Conn]*activeConn
	rewriteHosts map[string]struct{}
}

// activeConn tracks an accepted loopback connection's target .tunn origin and
// upstream stream once routed, so SetRewriteHosts can close pooled keep-alive
// connections whose rewrite mode changed.
type activeConn struct {
	origin string
	remote io.Closer
}

// Start listens on 127.0.0.1:0, generates this run's SOCKS5 credentials and
// serves the proxy in the background. Close stops it.
func Start(cfg Config) (*Server, error) {
	user, err := randToken()
	if err != nil {
		return nil, err
	}
	pass, err := randToken()
	if err != nil {
		return nil, err
	}
	var prodDialer *dialer
	d := cfg.Dialer
	if d == nil {
		if cfg.Signer == nil {
			return nil, errors.New("socks: no caller key")
		}
		// quic-go's buffer-size advisory (which the kernel's rmem_max can force
		// even on a plain *net.UDPConn) is silenced unless TUNN_DEBUG is true,
		// so the embedding GUI's stderr stays clean. Same treatment as
		// internal/device/bridge, whose dial engine this package shares.
		device.QuietStdLog()
		cache := cfg.Cache
		if cache == nil {
			cache = device.NewMemStore()
		}
		prodDialer = &dialer{
			relay: cfg.Relay, user: sshUser(cfg.User),
			signer: cfg.Signer, relayKey: cfg.RelayHostKey, relayKeyPin: cfg.RelayHostKeyPin,
			log: cfg.Log, cache: cache,
		}
		d = prodDialer
	}
	exitDial := cfg.ExitDial
	if exitDial == nil && cfg.Signer != nil {
		if prodDialer == nil {
			cache := cfg.Cache
			if cache == nil {
				cache = device.NewMemStore()
			}
			prodDialer = &dialer{
				relay: cfg.Relay, user: sshUser(cfg.User),
				signer: cfg.Signer, relayKey: cfg.RelayHostKey, relayKeyPin: cfg.RelayHostKeyPin,
				log: cfg.Log, cache: cache,
			}
		}
		exitDial = prodDialer.DialExit
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	logw := cfg.Log
	if logw == nil {
		logw = io.Discard
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Server{
		ln: ln, user: user, pass: pass, dialer: d,
		exitClient: exit.NewClient(exit.ClientConfig{Dial: exitDial, Log: logw}),
		exitRouter: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		directDial: net.DialTimeout,
		ctx:        ctx, cancel: cancel, log: logw,
		nodes: map[string]*nodeState{}, conns: map[net.Conn]*activeConn{},
		rewriteHosts: map[string]struct{}{},
	}
	s.UpdateNodes(cfg.Nodes)
	s.wg.Add(1)
	go s.serve(ln)
	return s, nil
}

// Addr is the loopback address ("127.0.0.1:<port>") the browser is configured
// with. It changes only when a Reset could not reuse the previous port.
func (s *Server) Addr() string {
	s.lnMu.Lock()
	defer s.lnMu.Unlock()
	return s.ln.Addr().String()
}

// Username is this run's random SOCKS5 username.
func (s *Server) Username() string { return s.user }

// Password is this run's random SOCKS5 password.
func (s *Server) Password() string { return s.pass }

// UpdateNodes replaces the node map atomically. A node that is removed, or
// whose host key changed, has its pooled SSH client closed at once; a node that
// keeps its host key keeps its pool.
func (s *Server) UpdateNodes(nodes []NodeEntry) {
	next := make(map[string]*nodeState, len(nodes))
	s.mu.Lock()
	prev := s.nodes
	for _, e := range nodes {
		key := nodeKey(e.Name)
		if key == "" {
			continue
		}
		if old := prev[key]; old != nil && old.hostKey == e.HostKey {
			next[key] = old
			continue
		}
		next[key] = newNodeState(e)
	}
	s.nodes = next
	s.mu.Unlock()
	// Close the pool of every node that did not survive the update.
	for key, old := range prev {
		if next[key] != old {
			old.close()
		}
	}
	// If the currently selected exit node was removed, lost its pinned host
	// key, or rotated its host key, clear the exit selection.
	if s.exitClient != nil {
		if sel := s.exitClient.SelectedNode(); sel.Name != "" {
			ns := next[nodeKey(sel.Name)]
			if ns == nil || ns.pub == nil || strings.TrimSpace(ns.hostKey) == "" || ns.hostKey != sel.HostKey {
				s.exitClient.ClearIfSelected(sel)
			}
		}
	}
}

// SetExit selects (or clears, when nodeName is empty) the exit node used for
// outbound public traffic. Selecting a node verifies it exists in the room with
// a pinned host key and immediately dials its QUIC exit transport. On dial
// failure, the failed selection is cleared so public traffic falls back to
// direct instead of wedging on a broken exit node.
func (s *Server) SetExit(ctx context.Context, nodeName string) (exit.Status, error) {
	if s.exitClient == nil {
		return exit.StatusIdle, errors.New("socks: exit client unavailable")
	}
	trimmed := strings.TrimSpace(nodeName)
	if trimmed == "" {
		return s.exitClient.Select(ctx, exit.ExitNode{})
	}
	s.mu.Lock()
	ns := s.nodes[nodeKey(trimmed)]
	s.mu.Unlock()
	if ns == nil {
		return s.exitClient.Status(), fmt.Errorf("socks: unknown exit node %q", trimmed)
	}
	if ns.pub == nil || strings.TrimSpace(ns.hostKey) == "" {
		return s.exitClient.Status(), fmt.Errorf("socks: exit node %q has no pinned host key", ns.entry.Name)
	}
	target := exit.ExitNode{
		Name:    ns.entry.Name,
		HostKey: ns.hostKey,
	}
	return s.exitClient.SelectOrClear(ctx, target)
}

// SetExitRoute updates the exit routing policy used when an exit node is
// active (e.g. "", "all", "bypass:86", "only:86"). It returns the canonical
// policy string ("" for ModeAll).
func (s *Server) SetExitRoute(raw string) (string, error) {
	p, err := exitroute.ParsePolicy(raw)
	if err != nil {
		return "", err
	}
	if s.exitRouter != nil {
		s.exitRouter.SetPolicy(p)
	}
	return p.String(), nil
}

// ExitRoute returns the canonical exit routing policy string ("" for ModeAll).
func (s *Server) ExitRoute() string {
	if s.exitRouter == nil {
		return ""
	}
	return s.exitRouter.Policy().String()
}

// SetRewriteHosts atomically replaces the set of <node>.tunn:<port> origins
// whose HTTP Host/Origin/Referer headers are rewritten to localhost. Invalid or
// empty entries are ignored. Active connections for any origin whose rewrite
// state changed are closed immediately so pooled HTTP/1.1 keep-alive sockets
// re-dial under the new mode. The set is preserved across Reset.
func (s *Server) SetRewriteHosts(origins []string) {
	next := make(map[string]struct{}, len(origins))
	for _, raw := range origins {
		if key := httprewrite.NormalizeOrigin(raw); key != "" {
			next[key] = struct{}{}
		}
	}
	var toClose []io.Closer
	s.mu.Lock()
	prev := s.rewriteHosts
	s.rewriteHosts = next
	for c, ac := range s.conns {
		if ac.origin == "" {
			continue
		}
		_, was := prev[ac.origin]
		_, now := next[ac.origin]
		if was != now {
			toClose = append(toClose, c)
			if ac.remote != nil {
				toClose = append(toClose, ac.remote)
			}
		}
	}
	s.mu.Unlock()
	for _, cl := range toClose {
		_ = cl.Close()
	}
}

// rewriteOriginKey returns the canonical "<node>.tunn:<port>" key for a valid
// single-label .tunn host, or "" if host is not a .tunn node.
func rewriteOriginKey(host, port string) string {
	norm := httprewrite.NormalizeHost(host)
	if _, ok := tunnNode(norm); !ok {
		return ""
	}
	if port == "" {
		port = "80"
	}
	return norm + ":" + port
}

// shouldRewriteHost reports whether HTTP traffic for host:port has localhost
// Host-header rewriting enabled. Only valid single-label <node>.tunn hosts can
// match.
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

// registerConnOrigin atomically records a routed connection's target .tunn
// origin and upstream stream and returns whether Host-header rewriting is
// currently enabled for that origin. Doing both under s.mu prevents a
// concurrent SetRewriteHosts from toggling the origin without evicting c.
func (s *Server) registerConnOrigin(c net.Conn, host, port string, remote io.Closer) bool {
	key := rewriteOriginKey(host, port)
	s.mu.Lock()
	defer s.mu.Unlock()
	if ac, ok := s.conns[c]; ok {
		ac.origin = key
		ac.remote = remote
	}
	if key == "" {
		return false
	}
	_, ok := s.rewriteHosts[key]
	return ok
}

// Reset drops every pooled SSH client and every active loopback connection, then
// re-binds the 127.0.0.1 listener. A mobile app calls it on foreground resume:
// iOS reclaims a suspended process's listening sockets, so the listener has to
// be re-established or the browser keeps dialing a dead loopback port.
//
// The previous port is reused when it is free, so the browser's configured proxy
// address keeps working; when it cannot be rebound (EADDRINUSE), a fresh
// ephemeral port is bound. Reset returns the address in effect afterwards, which
// the caller re-points the web view at when it changed. It is a no-op returning
// an error after Close, so it never leaks a listener nothing would close.
func (s *Server) Reset() (string, error) {
	s.mu.Lock()
	states := make([]*nodeState, 0, len(s.nodes))
	for _, ns := range s.nodes {
		states = append(states, ns)
	}
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, ns := range states {
		ns.close()
	}
	for _, c := range conns {
		_ = c.Close()
	}
	if s.exitClient != nil {
		s.exitClient.Reset()
	}

	s.lnMu.Lock()
	defer s.lnMu.Unlock()
	// Racing Close already cancelled the server; re-listening here would leave a
	// listener serving a context that is gone.
	if s.ctx.Err() != nil {
		return "", errClosed
	}
	prev := s.ln.Addr().String()
	// Closing the old listener makes any stalled serve() exit on its Accept
	// error instead of spinning on the defunct socket.
	_ = s.ln.Close()
	ln, err := net.Listen("tcp", prev)
	if err != nil {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return "", err
		}
	}
	s.ln = ln
	s.wg.Add(1)
	go s.serve(ln)
	return ln.Addr().String(), nil
}

// Close cancels the context, closes the listener, and closes every pooled SSH
// client and active connection.
func (s *Server) Close() error {
	s.cancel()
	s.lnMu.Lock()
	ln := s.ln
	s.lnMu.Unlock()
	err := ln.Close()
	s.mu.Lock()
	states := make([]*nodeState, 0, len(s.nodes))
	for _, ns := range s.nodes {
		states = append(states, ns)
	}
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, ns := range states {
		ns.close()
	}
	for _, c := range conns {
		_ = c.Close()
	}
	if s.exitClient != nil {
		_ = s.exitClient.Close()
	}
	s.wg.Wait()
	return err
}

func (s *Server) logf(format string, args ...any) {
	if s.log == nil {
		return
	}
	s.logMu.Lock()
	defer s.logMu.Unlock()
	fmt.Fprintf(s.log, "tunn.sh: socks: "+format+"\n", args...)
}

// serve accepts loopback connections on ln until it is closed. Each call owns
// exactly one listener, so a Reset that swaps the listener leaves the old
// goroutine exiting cleanly instead of racing to accept on the new one.
func (s *Server) serve(ln net.Listener) {
	defer s.wg.Done()
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns[c] = &activeConn{}
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handle(c)
		}()
	}
}

// handle serves one loopback connection: greet, authenticate, read the
// request, route it, and splice.
func (s *Server) handle(c net.Conn) {
	defer func() {
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
		_ = c.Close()
	}()
	_ = c.SetDeadline(time.Now().Add(handshakeTimeout))
	br := bufio.NewReader(c)
	head, err := br.Peek(1)
	if err != nil {
		s.logf("peek from %s: %v", c.RemoteAddr(), err)
		return
	}
	if head[0] != socksVersion && head[0] >= 'A' && head[0] <= 'Z' {
		s.handleHTTP(c, br)
		return
	}
	bc := &bufConn{Conn: c, r: br}
	req, err := s.handshake(bc)
	if err != nil {
		var se *socksError
		if errors.As(err, &se) {
			_ = writeReply(c, se.code)
		}
		s.logf("handshake from %s: %v", c.RemoteAddr(), err)
		return
	}
	_ = c.SetDeadline(time.Time{})

	remote, err := s.open(req)
	if err != nil {
		_ = writeReply(c, replyCode(err))
		s.logf("%s:%s: %v", req.host, req.port, err)
		return
	}
	if err := writeReply(c, repSuccess); err != nil {
		_ = remote.Close()
		return
	}
	if s.registerConnOrigin(c, req.host, req.port, remote) {
		s.spliceOrRewriteHTTP(c, br, remote, req.host, req.port)
		return
	}
	httprewrite.Splice(bc, nil, remote, 0)
}

// handshake runs the SOCKS5 greeting, the RFC 1929 auth exchange and the
// CONNECT request, in that order. It writes the greeting/auth replies itself,
// since the client needs them before it can proceed at all.
func (s *Server) handshake(c net.Conn) (request, error) {
	var head [2]byte
	if _, err := io.ReadFull(c, head[:]); err != nil {
		return request{}, err
	}
	if head[0] != socksVersion {
		return request{}, fmt.Errorf("not SOCKS5 (version 0x%02x)", head[0])
	}
	methods := make([]byte, int(head[1]))
	if _, err := io.ReadFull(c, methods); err != nil {
		return request{}, err
	}
	if !bytes.Contains(methods, []byte{methodUserPass}) {
		_, _ = c.Write([]byte{socksVersion, methodNone})
		return request{}, errors.New("client offered no username/password method")
	}
	if _, err := c.Write([]byte{socksVersion, methodUserPass}); err != nil {
		return request{}, err
	}
	if _, err := s.auth(c); err != nil {
		return request{}, err
	}
	return s.readRequest(c)
}

// auth performs the RFC 1929 username/password exchange. It replies 0x00 on a
// match and 0x01 otherwise (in constant time), so a wrong password is a clean
// refusal rather than a dropped connection.
func (s *Server) auth(c net.Conn) (byte, error) {
	var head [2]byte
	if _, err := io.ReadFull(c, head[:]); err != nil {
		return 0, err
	}
	if head[0] != authVersion {
		return 0, fmt.Errorf("bad auth version 0x%02x", head[0])
	}
	uname := make([]byte, int(head[1]))
	if _, err := io.ReadFull(c, uname); err != nil {
		return 0, err
	}
	var plen [1]byte
	if _, err := io.ReadFull(c, plen[:]); err != nil {
		return 0, err
	}
	pass := make([]byte, int(plen[0]))
	if _, err := io.ReadFull(c, pass); err != nil {
		return 0, err
	}
	ok := subtle.ConstantTimeCompare(uname, []byte(s.user)) == 1 &&
		subtle.ConstantTimeCompare(pass, []byte(s.pass)) == 1
	status := byte(0x01)
	if ok {
		status = 0x00
	}
	if _, err := c.Write([]byte{authVersion, status}); err != nil {
		return status, err
	}
	if !ok {
		return status, errors.New("bad username or password")
	}
	return status, nil
}

// request is one parsed SOCKS5 CONNECT: a normalized host and a decimal port.
type request struct {
	host string
	port string
}

// readRequest parses the CONNECT request. A parse failure that the protocol
// can be told about (a non-CONNECT command, an unknown address type) comes back
// as a *socksError carrying the reply code the caller must send.
func (s *Server) readRequest(c net.Conn) (request, error) {
	var head [4]byte
	if _, err := io.ReadFull(c, head[:]); err != nil {
		return request{}, err
	}
	if head[0] != socksVersion {
		return request{}, fmt.Errorf("bad request version 0x%02x", head[0])
	}
	if head[1] != cmdConnect {
		return request{}, &socksError{code: repCommandNotSupported, msg: fmt.Sprintf("unsupported command 0x%02x", head[1])}
	}
	host, err := readAddr(c, head[3])
	if err != nil {
		return request{}, &socksError{code: repAddrNotSupported, msg: err.Error()}
	}
	var port [2]byte
	if _, err := io.ReadFull(c, port[:]); err != nil {
		return request{}, err
	}
	return request{
		host: httprewrite.NormalizeHost(host),
		port: strconv.Itoa(int(binary.BigEndian.Uint16(port[:]))),
	}, nil
}

// readAddr reads a DST.ADDR of the given address type (RFC 1928 §5).
func readAddr(c net.Conn, atyp byte) (string, error) {
	switch atyp {
	case atypIPv4:
		var b [4]byte
		if _, err := io.ReadFull(c, b[:]); err != nil {
			return "", err
		}
		return net.IP(b[:]).String(), nil
	case atypIPv6:
		var b [16]byte
		if _, err := io.ReadFull(c, b[:]); err != nil {
			return "", err
		}
		return net.IP(b[:]).String(), nil
	case atypDomain:
		var n [1]byte
		if _, err := io.ReadFull(c, n[:]); err != nil {
			return "", err
		}
		b := make([]byte, int(n[0]))
		if _, err := io.ReadFull(c, b); err != nil {
			return "", err
		}
		return string(b), nil
	}
	return "", fmt.Errorf("unsupported address type 0x%02x", atyp)
}

// isSelfTarget reports whether host:port targets this Server's own bound
// loopback port, preventing local proxy-to-self connection loops.
func (s *Server) isSelfTarget(host, port string) bool {
	if port == "" {
		return false
	}
	s.lnMu.Lock()
	ln := s.ln
	s.lnMu.Unlock()
	if ln == nil {
		return false
	}
	_, boundPortStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		return false
	}
	boundPort, err := strconv.ParseUint(boundPortStr, 10, 16)
	if err != nil || boundPort == 0 {
		return false
	}
	reqPort, err := strconv.ParseUint(strings.TrimSpace(port), 10, 16)
	if err != nil || reqPort != boundPort {
		return false
	}
	h := strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	if h == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(h)
	return err == nil && ip.Unmap().IsLoopback()
}

// isActiveExitIP reports whether host is a literal IP matching the active exit
// node's own remote IP (preventing hairpinning on NAT/EIP hosts).
func (s *Server) isActiveExitIP(host string) bool {
	if s.exitClient == nil {
		return false
	}
	exitIP := s.exitClient.RemoteIP()
	if !exitIP.IsValid() {
		return false
	}
	h := strings.TrimRight(strings.ToLower(strings.TrimSpace(host)), ".")
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	ip, err := netip.ParseAddr(h)
	return err == nil && ip.Zone() == "" && ip.Unmap() == exitIP
}

// shouldUseExit reports whether host should route through the active exit node.
func (s *Server) shouldUseExit(host string) bool {
	if s.exitClient == nil || s.exitClient.SelectedNode().Name == "" {
		return false
	}
	if s.isActiveExitIP(host) {
		return false
	}
	return s.exitRouter != nil && s.exitRouter.Match(host) == exitroute.ActionExit
}

// open routes one request: a ".tunn" host goes to its node's loopback, public
// targets matched by exitRouter go through the active exit node when one is
// selected, and everything else is dialed directly.
func (s *Server) open(req request) (io.ReadWriteCloser, error) {
	if strings.HasSuffix(req.host, naming.TargetSuffix) {
		name, ok := tunnNode(req.host)
		if !ok {
			return nil, &socksError{code: repHostUnreachable, msg: "not a node name: " + req.host}
		}
		return s.openNode(name, req.port)
	}
	if s.isSelfTarget(req.host, req.port) {
		return nil, &socksError{code: repConnectionNotAllowed, msg: "refusing self-connection"}
	}
	if s.shouldUseExit(req.host) {
		portNum, err := strconv.ParseUint(strings.TrimSpace(req.port), 10, 16)
		if err != nil || portNum == 0 {
			return nil, &socksError{code: repGeneralFailure, msg: "invalid port: " + req.port}
		}
		dctx, cancel := context.WithTimeout(s.ctx, directDialTimeout)
		defer cancel()
		c, err := s.exitClient.DialTCP(dctx, req.host, uint16(portNum))
		if err == nil {
			return c, nil
		}
		if !errors.Is(err, exit.ErrNoExitNode) {
			return nil, &socksError{code: repHostUnreachable, msg: "exit dial " + req.host + ":" + req.port + ": " + err.Error()}
		}
		// Exit node was cleared between SelectedNode() and DialTCP(); fall
		// through to direct dial.
	}
	c, err := s.directDial("tcp", net.JoinHostPort(req.host, req.port), directDialTimeout)
	if err != nil {
		return nil, err
	}
	return c, nil
}

// openNode returns a stream to 127.0.0.1:<port> on the named node, over that
// node's pooled SSH client. A pooled client that fails to open the channel is
// evicted and dialed once more, so a connection the network dropped while the
// app was backgrounded heals on the next request.
func (s *Server) openNode(name, port string) (io.ReadWriteCloser, error) {
	s.mu.Lock()
	ns := s.nodes[nodeKey(name)]
	s.mu.Unlock()
	if ns == nil {
		return nil, &socksError{code: repHostUnreachable, msg: "unknown node " + name}
	}
	if ns.pub == nil {
		return nil, &socksError{code: repHostUnreachable, msg: "node " + name + " has no pinned host key"}
	}

	// Fast path: a pooled client is normally live, and opening a channel on it
	// is concurrent, so parallel browser streams to one node do not serialize.
	if cl := ns.current(); cl != nil {
		if ch, err := dialChannel(cl, port); err == nil {
			return ch, nil
		}
		ns.drop(cl)
	}

	// Slow path: dial (or redial) this node's one client, serialized on the
	// node so a burst of requests opens exactly one connection.
	ns.mu.Lock()
	defer ns.mu.Unlock()
	if cl := ns.client; cl != nil {
		if ch, err := dialChannel(cl, port); err == nil {
			return ch, nil
		}
		ns.evictLocked()
	}
	dctx, cancel := context.WithTimeout(s.ctx, nodeDialTimeout)
	defer cancel()
	cl, release, err := s.dialer.Dial(dctx, ns.entry.Name, ns.pub)
	if err != nil {
		return nil, &socksError{code: repHostUnreachable, msg: "node " + name + ": " + err.Error()}
	}
	// A concurrent UpdateNodes may have replaced the node while we dialed.
	s.mu.Lock()
	cur := s.nodes[nodeKey(name)]
	s.mu.Unlock()
	if cur != ns {
		release()
		_ = cl.Close()
		return nil, &socksError{code: repHostUnreachable, msg: "node " + name + " changed while dialing"}
	}
	ns.client, ns.release = cl, release
	ch, err := dialChannel(cl, port)
	if err != nil {
		ns.evictLocked()
		return nil, &socksError{
			code: repConnectionRefused,
			msg:  "node " + name + " port " + port + ": " + err.Error(),
		}
	}
	return ch, nil
}

// dialChannel opens the node-side byte stream: a direct-tcpip channel to the
// node's own loopback, which its sshd dials. `client.Dial` is the ssh client's
// wrapper for exactly that channel type.
func dialChannel(cl *ssh.Client, port string) (io.ReadWriteCloser, error) {
	return cl.Dial("tcp", net.JoinHostPort("127.0.0.1", port))
}

// writeReply writes a SOCKS5 reply with the conventional 0.0.0.0:0 bound
// address (RFC 1928 §6).
func writeReply(w io.Writer, rep byte) error {
	_, err := w.Write([]byte{socksVersion, rep, 0x00, atypIPv4, 0, 0, 0, 0, 0, 0})
	return err
}

// socksError is a routing failure with the SOCKS5 reply code the client should
// see.
type socksError struct {
	code byte
	msg  string
}

func (e *socksError) Error() string { return e.msg }

// replyCode maps a routing error to its SOCKS5 reply: a node-side failure is
// "host unreachable" and anything else (the direct dial) is "connection
// refused".
func replyCode(err error) byte {
	var se *socksError
	if errors.As(err, &se) {
		return se.code
	}
	return repConnectionRefused
}

// nodeState is one known node and its pooled client. Server.mu guards the map;
// nodeState.mu guards the pool entry and serializes dials for this node, so a
// burst of requests opens one connection.
type nodeState struct {
	entry   NodeEntry
	hostKey string
	pub     ssh.PublicKey

	mu      sync.Mutex
	client  *ssh.Client
	release func()
}

func newNodeState(e NodeEntry) *nodeState {
	ns := &nodeState{entry: e, hostKey: e.HostKey}
	if pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(e.HostKey)); err == nil {
		ns.pub = pub
	}
	return ns
}

// current returns the pooled client, if any.
func (ns *nodeState) current() *ssh.Client {
	ns.mu.Lock()
	defer ns.mu.Unlock()
	return ns.client
}

// drop closes the pooled client if it is still the one the caller used (a
// concurrent redial may already have replaced it).
func (ns *nodeState) drop(cl *ssh.Client) {
	ns.mu.Lock()
	defer ns.mu.Unlock()
	if ns.client == cl {
		ns.evictLocked()
	}
}

// evictLocked tears down the pooled client. The caller holds ns.mu.
func (ns *nodeState) evictLocked() {
	cl, release := ns.client, ns.release
	ns.client, ns.release = nil, nil
	if release != nil {
		release()
	}
	if cl != nil {
		_ = cl.Close()
	}
}

// close tears down the pooled client, whatever its state.
func (ns *nodeState) close() {
	ns.mu.Lock()
	defer ns.mu.Unlock()
	ns.evictLocked()
}

// tunnNode reports whether host addresses a room node, and returns its name.
// Only a valid single-label "laptop.tunn" form routes: bare ".tunn",
// multi-label "a.b.tunn", and invalid labels are rejected.
func tunnNode(host string) (string, bool) {
	if !strings.HasSuffix(host, naming.TargetSuffix) {
		return "", false
	}
	name := strings.TrimSuffix(host, naming.TargetSuffix)
	if !naming.ValidName(name) {
		return "", false
	}
	return name, true
}

// nodeKey is the map key one node name is stored under.
func nodeKey(name string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(name), "."))
}

// sshUser is the ssh user for both hops: the relay auths by key, and a node's
// inner sshd authorizes by key too, so the name is a formality with a stable
// default.
func sshUser(user string) string {
	if user != "" {
		return user
	}
	return "tunn"
}

// randToken is one per-start credential: 16 random bytes, hex.
func randToken() (string, error) {
	b := make([]byte, tokenBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
