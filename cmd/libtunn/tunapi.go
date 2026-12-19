// TUN system-VPN C-API logic, kept out of the cgo file so it can be
// unit-tested: a Go test cannot import "C" itself, so the exported shims in
// export.go are thin wrappers and the JSON/session contract lives here
// (mirroring socksapi.go / dialapi.go).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device"
	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/naming"
	"tunn.sh/internal/socks"
	"tunn.sh/internal/tun"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/stun"
)

const (
	tunSetExitTimeout  = 15 * time.Second
	tunNodeDialTimeout = 15 * time.Second
)

// errUnknownTUN is the reply for a handle no live TUN engine owns.
var errUnknownTUN = errors.New("unknown tun instance")

// openTUNFromFD opens an OS TUN file descriptor as a wireguard-go tun.Device.
// Package var so unit tests can substitute an in-memory mock tun.Device.
var openTUNFromFD = tun.OpenTUNFromFD

// closeOwnedTUNFD closes an OS TUN file descriptor owned by tunStart when
// validation fails before openTUNFromFD takes ownership. Package var so unit
// tests using synthetic fd numbers can stub it.
var closeOwnedTUNFD = func(fd int) {
	if fd > 0 {
		_ = syscall.Close(fd)
	}
}

// tunProtectCallback stores the optional process-wide socket protection hook
// registered by Android (VpnService.protect(fd)) via tunn_tun_set_protect_callback.
// When non-nil, it takes precedence over Darwin's per-instance InterfaceBinder.
var tunProtectCallback atomic.Pointer[func(int) error]

func setTunProtectCallback(fn func(int) error) {
	if fn == nil {
		tunProtectCallback.Store(nil)
		return
	}
	tunProtectCallback.Store(&fn)
}

type tunNodeDialer interface {
	Dial(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error)
}

type tunDialerConfig struct {
	relay         string
	user          string
	signer        ssh.Signer
	relayKey      ssh.HostKeyCallback
	relayKeyPin   string
	cache         link.CacheStore
	pool          *relayssh.RelayPool
	socketControl func(network, address string, c syscall.RawConn) error
	resolver      func() *net.Resolver
	resolveDirect func(ctx context.Context, host string) (netip.Addr, error)
	log           io.Writer
}

// tunExitDialFactory and tunNodeDialFactory build the production exit and node
// dialers for a TUN engine. Package vars so unit tests can inject fakes.
var (
	tunExitDialFactory = func(cfg tunDialerConfig) exit.DialFunc {
		d := &tunDialer{cfg: cfg}
		return d.DialExit
	}
	tunNodeDialFactory = func(cfg tunDialerConfig) tunNodeDialer {
		return &tunDialer{cfg: cfg}
	}
)

var (
	tunMu        sync.Mutex
	tunSeq       uint64
	tunInstances = map[string]*tunInstance{}
)

type tunNodeState struct {
	entry   socks.NodeEntry
	hostKey string
	pub     ssh.PublicKey

	mu      sync.Mutex
	client  *ssh.Client
	release func()
}

func newTunNodeState(e socks.NodeEntry) *tunNodeState {
	ns := &tunNodeState{
		entry:   e,
		hostKey: e.HostKey,
	}
	if strings.TrimSpace(e.HostKey) != "" {
		if pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(e.HostKey)); err == nil {
			ns.pub = pub
		}
	}
	return ns
}

func (ns *tunNodeState) current() *ssh.Client {
	ns.mu.Lock()
	cl := ns.client
	ns.mu.Unlock()
	return cl
}

func (ns *tunNodeState) drop(cl *ssh.Client) {
	ns.mu.Lock()
	defer ns.mu.Unlock()
	if ns.client == cl {
		ns.evictLocked()
	}
}

func (ns *tunNodeState) evictLocked() {
	cl := ns.client
	rel := ns.release
	ns.client = nil
	ns.release = nil
	if cl != nil {
		_ = cl.Close()
	}
	if rel != nil {
		rel()
	}
}

func (ns *tunNodeState) close() {
	ns.mu.Lock()
	ns.evictLocked()
	ns.mu.Unlock()
}

func tunLogf(w io.Writer, format string, args ...any) {
	if w == nil || w == io.Discard {
		return
	}
	_, _ = fmt.Fprintf(w, format+"\n", args...)
}

type tunInstance struct {
	engine     atomic.Pointer[tun.Engine]
	exitClient *exit.Client
	binder     *tun.InterfaceBinder
	pool       *relayssh.RelayPool
	nodeDialer tunNodeDialer
	logw       io.Writer

	ctx    context.Context
	cancel context.CancelFunc

	mu    sync.Mutex
	nodes map[string]*tunNodeState

	closeOnce sync.Once
}

func (inst *tunInstance) protectFD(fd int) error {
	if p := tunProtectCallback.Load(); p != nil && *p != nil {
		return (*p)(fd)
	}
	return inst.binder.ProtectFD(fd)
}

func tunNodeKey(name string) string {
	k := strings.ToLower(strings.TrimSpace(name))
	k = strings.TrimSuffix(k, naming.TargetSuffix)
	return strings.TrimSpace(k)
}

func (inst *tunInstance) updateNodes(nodes []socks.NodeEntry) {
	next := make(map[string]*tunNodeState, len(nodes))
	inst.mu.Lock()
	prev := inst.nodes
	for _, e := range nodes {
		key := tunNodeKey(e.Name)
		if key == "" {
			continue
		}
		if old := prev[key]; old != nil && old.hostKey == e.HostKey {
			next[key] = old
			continue
		}
		next[key] = newTunNodeState(e)
	}
	inst.nodes = next
	inst.mu.Unlock()

	for key, old := range prev {
		if next[key] != old {
			old.close()
		}
	}

	// If the currently selected exit node was removed, lost its pinned host
	// key, or rotated its host key, clear the exit selection.
	if inst.exitClient != nil {
		if sel := inst.exitClient.SelectedNode(); sel.Name != "" {
			ns := next[tunNodeKey(sel.Name)]
			if ns == nil || ns.pub == nil || strings.TrimSpace(ns.hostKey) == "" || ns.hostKey != sel.HostKey {
				inst.exitClient.ClearIfSelected(sel)
			}
		}
	}
}

func (inst *tunInstance) setExit(ctx context.Context, nodeName string) (exit.Status, error) {
	if inst.exitClient == nil {
		return exit.StatusIdle, errors.New("tun: exit client unavailable")
	}
	trimmed := strings.TrimSpace(nodeName)
	if trimmed == "" {
		return inst.exitClient.Select(ctx, exit.ExitNode{})
	}
	inst.mu.Lock()
	ns := inst.nodes[tunNodeKey(trimmed)]
	inst.mu.Unlock()
	if ns == nil {
		return inst.exitClient.Status(), fmt.Errorf("tun: unknown exit node %q", trimmed)
	}
	if ns.pub == nil || strings.TrimSpace(ns.hostKey) == "" {
		return inst.exitClient.Status(), fmt.Errorf("tun: exit node %q has no pinned host key", ns.entry.Name)
	}
	target := exit.ExitNode{
		Name:    ns.entry.Name,
		HostKey: ns.hostKey,
	}
	return inst.exitClient.SelectOrClear(ctx, target)
}

func (inst *tunInstance) dialNode(ctx context.Context, node string, port uint16) (net.Conn, error) {
	key := tunNodeKey(node)
	inst.mu.Lock()
	ns := inst.nodes[key]
	inst.mu.Unlock()
	if ns == nil {
		return nil, fmt.Errorf("tun: unknown node %q", node)
	}
	if ns.pub == nil {
		return nil, fmt.Errorf("tun: node %q has no pinned host key", ns.entry.Name)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))

	// Fast path: reuse pooled SSH client.
	if cl := ns.current(); cl != nil {
		if conn, err := cl.DialContext(ctx, "tcp", addr); err == nil {
			return conn, nil
		}
		ns.drop(cl)
	}

	// Slow path: dial or redial this node's pooled SSH client.
	ns.mu.Lock()
	defer ns.mu.Unlock()
	if cl := ns.client; cl != nil {
		if conn, err := cl.DialContext(ctx, "tcp", addr); err == nil {
			return conn, nil
		}
		ns.evictLocked()
	}

	dctx, cancel := context.WithTimeout(ctx, tunNodeDialTimeout)
	defer cancel()
	cl, release, err := inst.nodeDialer.Dial(dctx, ns.entry.Name, ns.pub)
	if err != nil {
		return nil, fmt.Errorf("tun: node %s: %w", ns.entry.Name, err)
	}

	inst.mu.Lock()
	cur := inst.nodes[key]
	inst.mu.Unlock()
	if cur != ns {
		_ = cl.Close()
		if release != nil {
			release()
		}
		return nil, fmt.Errorf("tun: node %s replaced during dial", ns.entry.Name)
	}
	ns.client = cl
	ns.release = release

	conn, err := cl.DialContext(ctx, "tcp", addr)
	if err != nil {
		ns.evictLocked()
		return nil, err
	}
	return conn, nil
}

func (inst *tunInstance) close() {
	if inst == nil {
		return
	}
	inst.closeOnce.Do(func() {
		inst.cancel()
		if eng := inst.engine.Load(); eng != nil {
			_ = eng.Close()
		}
		if inst.exitClient != nil {
			_ = inst.exitClient.Close()
		}
		inst.mu.Lock()
		nodes := inst.nodes
		inst.nodes = nil
		inst.mu.Unlock()
		for _, ns := range nodes {
			ns.close()
		}
		if inst.pool != nil {
			_ = inst.pool.Close()
		}
	})
}

func lookupTUN(id string) *tunInstance {
	tunMu.Lock()
	defer tunMu.Unlock()
	return tunInstances[id]
}

// tunDirectHosts builds the list of dedicated STUN server hostnames whose IPs
// are pre-seeded as always-direct so NAT detection never hairpins through the
// exit node even when OS-cached DNS IPs are reused. The relay host itself
// (e.g. tunn.sh) is intentionally omitted here so TCP/HTTPS/SSH to tunn.sh can
// be accelerated by the exit node, while UDP/3478 STUN is always sent direct.
func tunDirectHosts() []string {
	hosts := make([]string, 0, len(stun.DefaultSecondaries))
	for _, raw := range stun.DefaultSecondaries {
		h := strings.TrimSpace(raw)
		if hostOnly, _, err := net.SplitHostPort(h); err == nil {
			h = hostOnly
		}
		h = strings.TrimSpace(h)
		if h != "" {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

// tunStart starts a pure-Go L3/L4 TUN engine on fd and returns:
//
//	{"id":"tun-1","node":"<exitNode>","status":"<status>"}   on success
//	{"error":"..."}                                          on failure
//
// Ownership of fd (> 0) transfers unconditionally to tunStart: on any error
// path (including argument validation before openTUNFromFD), fd is closed so
// native callers never leak or double-close the descriptor.
func tunStart(fd, mtu int, relay, user, keyPEM, hostKeyLine, nodesJSON, exitNode, routePolicy, upstreamDNS string) string {
	fdOwned := true
	defer func() {
		if fdOwned && fd > 0 {
			closeOwnedTUNFD(fd)
		}
	}()

	cfg, err := relayConfig(relay, user, keyPEM, hostKeyLine)
	if err != nil {
		return errorJSON(err)
	}
	nodes, err := parseNodes(nodesJSON)
	if err != nil {
		return errorJSON(err)
	}
	policy, err := exitroute.ParsePolicy(routePolicy)
	if err != nil {
		return errorJSON(err)
	}
	fdOwned = false
	dev, err := openTUNFromFD(fd, mtu)
	if err != nil {
		return errorJSON(err)
	}

	device.QuietStdLog()

	var cache link.CacheStore
	if libtunnCache != nil {
		cache = libtunnCache
	} else {
		cache = device.NewMemStore()
	}

	logw := appDebugLog.writerFor("tun")
	if logw == nil {
		logw = io.Discard
	}
	tunLogf(logw, "tun: start mtu=%d policy=%s exit=%s", mtu, policy.String(), strings.TrimSpace(exitNode))

	ctx, cancel := context.WithCancel(context.Background())
	inst := &tunInstance{
		binder: &tun.InterfaceBinder{},
		pool:   &relayssh.RelayPool{},
		logw:   logw,
		ctx:    ctx,
		cancel: cancel,
		nodes:  map[string]*tunNodeState{},
	}

	sshUser := cfg.User
	if sshUser == "" {
		sshUser = "tunn"
	}
	dcfg := tunDialerConfig{
		relay:         cfg.Relay,
		user:          sshUser,
		signer:        cfg.Signer,
		relayKey:      cfg.HostKey,
		relayKeyPin:   cfg.HostKeyPin,
		cache:         cache,
		pool:          inst.pool,
		socketControl: tun.ProtectControl(inst.protectFD),
		resolver: func() *net.Resolver {
			if eng := inst.engine.Load(); eng != nil {
				return eng.DirectResolver()
			}
			return nil
		},
		resolveDirect: func(ctx context.Context, host string) (netip.Addr, error) {
			if eng := inst.engine.Load(); eng != nil {
				return eng.ResolveDirectIP(ctx, host)
			}
			return netip.Addr{}, errors.New("tun: engine unavailable")
		},
		log: logw,
	}
	inst.nodeDialer = tunNodeDialFactory(dcfg)
	inst.exitClient = exit.NewClient(exit.ClientConfig{
		Dial: tunExitDialFactory(dcfg),
		Log:  logw,
	})
	inst.updateNodes(nodes)

	directHosts := tunDirectHosts()
	router := exitroute.New(policy)
	router.SetDirectHosts(directHosts)
	eng, err := tun.Start(tun.Config{
		Device:      dev,
		MTU:         mtu,
		UpstreamDNS: strings.TrimSpace(upstreamDNS),
		ProtectFD:   inst.protectFD,
		Router:      router,
		Exit:        inst.exitClient,
		DialNode:    inst.dialNode,
		DirectHosts: directHosts,
		Log:         logw,
	})
	if err != nil {
		tunLogf(logw, "tun: start failed err=%v", err)
		_ = dev.Close()
		inst.close()
		return errorJSON(err)
	}
	inst.engine.Store(eng)

	if strings.TrimSpace(exitNode) != "" {
		selCtx, selCancel := context.WithTimeout(ctx, tunSetExitTimeout)
		_, err := inst.setExit(selCtx, exitNode)
		selCancel()
		if err != nil {
			tunLogf(logw, "tun: start set exit failed node=%s err=%v", strings.TrimSpace(exitNode), err)
			inst.close()
			return errorJSON(err)
		}
	}

	tunMu.Lock()
	tunSeq++
	id := fmt.Sprintf("tun-%d", tunSeq)
	tunInstances[id] = inst
	tunMu.Unlock()

	return jsonString(map[string]any{
		"id":     id,
		"node":   inst.exitClient.SelectedNode().Name,
		"status": string(inst.exitClient.Status()),
	})
}

// tunStop idempotently stops and removes the TUN engine identified by id.
func tunStop(id string) string {
	tunMu.Lock()
	inst := tunInstances[id]
	delete(tunInstances, id)
	tunMu.Unlock()
	if inst != nil {
		tunLogf(inst.logw, "tun: stop")
		inst.close()
	}
	return okJSON()
}

// tunUpdateNodes updates the room node list on the running TUN engine.
func tunUpdateNodes(id, nodesJSON string) string {
	inst := lookupTUN(id)
	if inst == nil {
		return errorJSON(errUnknownTUN)
	}
	nodes, err := parseNodes(nodesJSON)
	if err != nil {
		return errorJSON(err)
	}
	inst.updateNodes(nodes)
	return okJSON()
}

// tunSetExit selects (or clears, when nodeName is empty) the exit node on the
// running TUN engine.
func tunSetExit(id, nodeName string) string {
	inst := lookupTUN(id)
	if inst == nil {
		return errorJSON(errUnknownTUN)
	}
	trimmed := strings.TrimSpace(nodeName)
	tunLogf(inst.logw, "tun: set exit node=%s", trimmed)
	ctx, cancel := context.WithTimeout(inst.ctx, tunSetExitTimeout)
	defer cancel()
	st, err := inst.setExit(ctx, nodeName)
	if err != nil {
		tunLogf(inst.logw, "tun: set exit failed node=%s err=%v", trimmed, err)
		return errorJSON(err)
	}
	selected := inst.exitClient.SelectedNode().Name
	tunLogf(inst.logw, "tun: set exit ok node=%s status=%s", selected, st)
	return jsonString(map[string]any{
		"ok":     true,
		"node":   selected,
		"status": string(st),
	})
}

// tunSetRoutePolicy parses and atomically updates the exit routing policy on
// the running TUN engine.
func tunSetRoutePolicy(id, policy string) string {
	inst := lookupTUN(id)
	if inst == nil {
		return errorJSON(errUnknownTUN)
	}
	p, err := exitroute.ParsePolicy(policy)
	if err != nil {
		return errorJSON(err)
	}
	if eng := inst.engine.Load(); eng != nil {
		eng.SetRoutePolicy(p)
	}
	return jsonString(map[string]any{
		"ok":     true,
		"policy": p.String(),
	})
}

// tunSetRewriteHosts replaces the set of <node>.tunn:<port> origins whose HTTP
// Host/Origin/Referer/Location headers are rewritten to localhost on the
// running TUN engine. An empty originsJSON or "[]" clears the set.
func tunSetRewriteHosts(id, originsJSON string) string {
	inst := lookupTUN(id)
	if inst == nil {
		return errorJSON(errUnknownTUN)
	}
	origins, err := parseOrigins(originsJSON)
	if err != nil {
		return errorJSON(err)
	}
	if eng := inst.engine.Load(); eng != nil {
		eng.SetRewriteHosts(origins)
	}
	return okJSON()
}

// tunSetDefaultInterface updates the Darwin InterfaceBinder physical interface
// index (IP_BOUND_IF / IPV6_BOUND_IF) on the running TUN engine. On an actual
// interface switch (Wi-Fi <-> Cellular), it also resets the private relay pool,
// evicts pooled node SSH clients, and resets the active exit transport (keeping
// the selected exit node intact) so subsequent traffic re-dials on the new
// interface immediately.
func tunSetDefaultInterface(id string, ifIndex uint32) string {
	inst := lookupTUN(id)
	if inst == nil {
		return errorJSON(errUnknownTUN)
	}
	prev := inst.binder.InterfaceIndex()
	inst.binder.SetInterfaceIndex(ifIndex)
	willReset := prev != 0 && prev != ifIndex
	tunLogf(inst.logw, "tun: default interface %d -> %d reset=%t", prev, ifIndex, willReset)
	if ifIndex != 0 && prev != ifIndex {
		if eng := inst.engine.Load(); eng != nil {
			// Re-seed direct STUN host IPs once a physical interface is bound
			// (both on initial Darwin startup and after Wi-Fi <-> Cellular roam).
			eng.RefreshDirectHosts()
		}
	}
	if willReset {
		if inst.pool != nil {
			inst.pool.Reset()
		}
		inst.mu.Lock()
		nodes := make([]*tunNodeState, 0, len(inst.nodes))
		for _, ns := range inst.nodes {
			nodes = append(nodes, ns)
		}
		inst.mu.Unlock()
		for _, ns := range nodes {
			ns.close()
		}
		if inst.exitClient != nil {
			inst.exitClient.Reset()
		}
	}
	return okJSON()
}

// tunStatus returns a live JSON status snapshot for the running TUN engine.
func tunStatus(id string) string {
	inst := lookupTUN(id)
	if inst == nil {
		return errorJSON(errUnknownTUN)
	}
	eng := inst.engine.Load()
	st := eng.Stats()
	return jsonString(map[string]any{
		"ok":     true,
		"node":   inst.exitClient.SelectedNode().Name,
		"status": string(inst.exitClient.Status()),
		"policy": eng.Policy().String(),
		"stats": map[string]any{
			"active_tcp":    st.ActiveTCP,
			"total_tcp":     st.TotalTCP,
			"active_udp":    st.ActiveUDP,
			"total_udp":     st.TotalUDP,
			"dns_queries":   st.DNSQueries,
			"fake_ip_alloc": st.FakeIPAlloc,
			"rx_bytes":      st.RxBytes,
			"tx_bytes":      st.TxBytes,
		},
	})
}

// tunDialer implements production node SSH dialing and QUIC exit dialing for
// the TUN engine, threading SocketControl through both UDP and relay TCP sockets.
type tunDialer struct {
	cfg tunDialerConfig
}

func (d *tunDialer) directResolver() *net.Resolver {
	if d.cfg.resolver != nil {
		return d.cfg.resolver()
	}
	return nil
}

// resolveDirectStunPrimary resolves the relay host's primary STUN address
// (<relayHost>:3478) over the protected direct resolver so dial never looks up
// tunn.sh through the TUN's own 198.18.0.1 Fake-IP DNS.
func (d *tunDialer) resolveDirectStunPrimary(ctx context.Context, dcfg *dial.Config) {
	if dcfg.StunPrimary != "" || d.cfg.resolveDirect == nil {
		return
	}
	relayHost := strings.TrimSpace(dcfg.Relay)
	if h, _, err := net.SplitHostPort(relayHost); err == nil {
		relayHost = h
	}
	relayHost = strings.Trim(strings.TrimSpace(relayHost), "[]")
	if relayHost == "" || strings.EqualFold(relayHost, "localhost") {
		return
	}
	if ip, err := netip.ParseAddr(relayHost); err == nil {
		if ip.IsLoopback() {
			return
		}
		dcfg.StunPrimary = net.JoinHostPort(ip.Unmap().String(), "3478")
		return
	}
	if ip, err := d.cfg.resolveDirect(ctx, relayHost); err == nil && ip.IsValid() {
		dcfg.StunPrimary = net.JoinHostPort(ip.Unmap().String(), "3478")
	}
}

func (d *tunDialer) Dial(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error) {
	target := strings.TrimSpace(node)
	if !strings.HasSuffix(strings.ToLower(target), naming.TargetSuffix) {
		target += naming.TargetSuffix
	}
	dcfg := dial.Config{
		Relay:         d.cfg.relay,
		Target:        target,
		Port:          "22",
		Log:           d.cfg.log,
		Cache:         d.cfg.cache,
		SocketControl: d.cfg.socketControl,
		RelayTransport: relayssh.NewRelayClient(relayssh.RelayClientConfig{
			Relay:         d.cfg.relay,
			User:          d.cfg.user,
			Target:        target,
			Port:          "22",
			Signer:        d.cfg.signer,
			HostKey:       d.cfg.relayKey,
			HostKeyPin:    d.cfg.relayKeyPin,
			Pool:          d.cfg.pool,
			SocketControl: d.cfg.socketControl,
			Resolver:      d.directResolver(),
		}),
	}
	device.ApplyDialEnv(&dcfg, "", "")
	dialCtx, dialCancel := context.WithTimeout(ctx, tunNodeDialTimeout)
	defer dialCancel()
	d.resolveDirectStunPrimary(dialCtx, &dcfg)
	conn, err := dial.Dial(dialCtx, dcfg)
	if err != nil {
		return nil, nil, fmt.Errorf("dial(relay=%s target=%s): %w", d.cfg.relay, target, err)
	}
	release := func() {
		_ = conn.Close()
	}

	auth := &ssh.ClientConfig{
		User:            d.cfg.user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(d.cfg.signer)},
		HostKeyCallback: ssh.FixedHostKey(hostKey),
	}
	cl, err := tunDialSSHConn(dialCtx, conn, target, auth)
	if err != nil {
		release()
		return nil, nil, err
	}
	return cl, release, nil
}

func tunDialSSHConn(ctx context.Context, conn net.Conn, addr string, cfg *ssh.ClientConfig) (*ssh.Client, error) {
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	deadline := time.Now().Add(tunNodeDialTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)

	type result struct {
		client *ssh.Client
		err    error
	}
	resCh := make(chan result)
	abandoned := make(chan struct{})
	go func() {
		sc, chans, reqs, err := ssh.NewClientConn(conn, addr, cfg)
		if err != nil {
			select {
			case resCh <- result{err: err}:
			case <-abandoned:
			}
			return
		}
		cl := ssh.NewClient(sc, chans, reqs)
		select {
		case resCh <- result{client: cl}:
		case <-abandoned:
			_ = cl.Close()
		}
	}()

	select {
	case res := <-resCh:
		if res.err != nil {
			_ = conn.Close()
			return nil, res.err
		}
		_ = conn.SetDeadline(time.Time{})
		return res.client, nil
	case <-ctx.Done():
		close(abandoned)
		_ = conn.SetDeadline(time.Now())
		_ = conn.Close()
		return nil, ctx.Err()
	}
}

type tunExitConnSession struct {
	sess *exit.Session
	ec   *dial.ExitConn
}

func (w *tunExitConnSession) DialTCP(ctx context.Context, host string, port uint16) (net.Conn, error) {
	return w.sess.DialTCP(ctx, host, port)
}

func (w *tunExitConnSession) OpenUDPSession() (exit.ExitUDPSession, error) {
	return w.sess.OpenUDP()
}

func (w *tunExitConnSession) RemoteIP() netip.Addr {
	if w == nil || w.ec == nil || w.ec.Conn == nil {
		return netip.Addr{}
	}
	return tunNetAddrIP(w.ec.Conn.RemoteAddr())
}

func (w *tunExitConnSession) Close() error {
	serr := w.sess.Close()
	cerr := w.ec.Close()
	if serr != nil {
		return serr
	}
	return cerr
}

func tunNetAddrIP(addr net.Addr) netip.Addr {
	if addr == nil {
		return netip.Addr{}
	}
	switch a := addr.(type) {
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
	default:
		if host, _, err := net.SplitHostPort(addr.String()); err == nil {
			if ip, err := netip.ParseAddr(host); err == nil && ip.Zone() == "" {
				return ip.Unmap()
			}
		}
	}
	return netip.Addr{}
}

func (d *tunDialer) DialExit(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
	target := strings.TrimSpace(node.Name)
	if target == "" {
		return exit.DialResult{}, exit.ErrNoExitNode
	}
	if !strings.HasSuffix(strings.ToLower(target), naming.TargetSuffix) {
		target += naming.TargetSuffix
	}
	dcfg := dial.Config{
		Relay:         d.cfg.relay,
		Target:        target,
		Port:          "22",
		Log:           d.cfg.log,
		Cache:         d.cfg.cache,
		SocketControl: d.cfg.socketControl,
		RelayTransport: relayssh.NewRelayClient(relayssh.RelayClientConfig{
			Relay:         d.cfg.relay,
			User:          d.cfg.user,
			Target:        target,
			Port:          "22",
			Signer:        d.cfg.signer,
			HostKey:       d.cfg.relayKey,
			HostKeyPin:    d.cfg.relayKeyPin,
			Pool:          d.cfg.pool,
			SocketControl: d.cfg.socketControl,
			Resolver:      d.directResolver(),
		}),
	}
	device.ApplyDialEnv(&dcfg, "", "")
	d.resolveDirectStunPrimary(ctx, &dcfg)
	tunLogf(d.cfg.log, "tun: dial exit target=%s", target)
	ec, err := dial.DialExitQUIC(ctx, dcfg)
	if err != nil {
		tunLogf(d.cfg.log, "tun: dial exit quic failed target=%s err=%v", target, err)
		if strings.Contains(err.Error(), "no path to ") {
			return exit.DialResult{}, fmt.Errorf("%w: %v", exit.ErrUDPBlocked, err)
		}
		return exit.DialResult{}, err
	}
	signerSource := func(context.Context) ([]ssh.Signer, func(), error) {
		return []ssh.Signer{d.cfg.signer}, nil, nil
	}
	sess, err := exit.DialSession(ctx, ec.Conn, nil, signerSource)
	if err != nil {
		tunLogf(d.cfg.log, "tun: dial exit auth failed target=%s err=%v", target, err)
		_ = ec.Close()
		return exit.DialResult{}, err
	}
	sess.SetPathKind(ec.PathKind)
	remoteIP := tunNetAddrIP(ec.Conn.RemoteAddr())
	remoteStr := "none"
	if remoteIP.IsValid() {
		remoteStr = remoteIP.String()
	}
	tunLogf(d.cfg.log, "tun: dial exit connected target=%s path=%s remote=%s", target, ec.PathKind, remoteStr)
	return exit.DialResult{
		Session:  &tunExitConnSession{sess: sess, ec: ec},
		PathKind: ec.PathKind,
		RemoteIP: remoteIP,
	}, nil
}
