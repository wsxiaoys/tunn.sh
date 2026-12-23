package serversim

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/server"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/listener"
	"tunn.sh/internal/x/testing/natlab"
)

// ── Simulation Options ──────────────────────────────────────────────────────

type simOptions struct {
	seed             int64
	callerNAT        natlab.NATKind
	targetNAT        natlab.NATKind
	directCandidates bool
	numPeerRelays    int

	directLatency    time.Duration
	peerRelayLatency time.Duration
	resumeGraceTTL   time.Duration

	disableRelayFirst bool
	disablePeerRelay  bool
	innerSSHAuth      bool

	headStart             time.Duration
	wanWindow             time.Duration
	peerRelayWindow       time.Duration
	upgradeDelay          time.Duration
	upgradeWindow         time.Duration
	upgradeCooldown       time.Duration
	upgradeBackoff        []time.Duration
	degradeCheckInterval  time.Duration
	degradeConfirmDelay   time.Duration
	degradeBackoff        []time.Duration
	pingInterval          time.Duration
	activeMigrateTimeout  time.Duration
	activeMigrateCooldown time.Duration
	carryoverSwapDelay    time.Duration
}

func defaultSimOptions(seed int64) simOptions {
	return simOptions{
		seed:                  seed,
		callerNAT:             natlab.Cone,
		targetNAT:             natlab.Cone,
		directCandidates:      true,
		numPeerRelays:         0,
		directLatency:         8 * time.Millisecond,
		peerRelayLatency:      15 * time.Millisecond,
		resumeGraceTTL:        30 * time.Second,
		headStart:             40 * time.Millisecond,
		wanWindow:             150 * time.Millisecond,
		peerRelayWindow:       250 * time.Millisecond,
		upgradeDelay:          200 * time.Millisecond,
		upgradeWindow:         400 * time.Millisecond,
		upgradeCooldown:       400 * time.Millisecond,
		upgradeBackoff:        []time.Duration{250 * time.Millisecond, 500 * time.Millisecond},
		degradeCheckInterval:  100 * time.Millisecond,
		degradeConfirmDelay:   200 * time.Millisecond,
		degradeBackoff:        []time.Duration{250 * time.Millisecond, 500 * time.Millisecond},
		pingInterval:          100 * time.Millisecond,
		activeMigrateTimeout:  250 * time.Millisecond,
		activeMigrateCooldown: 300 * time.Millisecond,
		carryoverSwapDelay:    100 * time.Millisecond,
	}
}

// ── Simulated Node (Real SSH Reverse Tunnel + Real listener.Listener) ───────

type simNode struct {
	sim        *serverSim
	name       string
	isTarget   bool
	sshSigner  gossh.Signer
	sshPubStr  string
	hostPriv   ed25519.PrivateKey
	hostSigner gossh.Signer
	hostPubStr string
	sshCfg     *gossh.ServerConfig
	ep         *natlab.Endpoint
	ln         *listener.Listener

	authMu   sync.RWMutex
	authKeys map[string]bool
	authFps  map[string]bool
	sshConns map[*gossh.ServerConn]string

	mu        sync.Mutex
	online    bool
	sshClient *gossh.Client
	yamuxSess *yamux.Session
	done      chan struct{}
}

func (n *simNode) candidates() []link.Candidate {
	if !n.isTarget {
		// Peer-relay nodes sit on natlab.Public: advertise both host and srflx
		// with the same public IP so Mesh.PickRelays recognizes directPublic()
		// even when both caller and target are behind Symmetric NAT.
		ap := n.ep.PublicAddr()
		return []link.Candidate{hostCand(ap), srflxCand(ap)}
	}
	if !n.sim.opts.directCandidates || n.ep.Kind() == natlab.Symmetric {
		return nil
	}
	ap := n.ep.PublicAddr()
	if n.ep.Kind() == natlab.Public {
		return []link.Candidate{hostCand(ap), srflxCand(ap)}
	}
	return []link.Candidate{srflxCand(ap)}
}

func (n *simNode) natClass() string {
	if !n.isTarget {
		return "cone"
	}
	if !n.sim.opts.directCandidates || n.ep.Kind() == natlab.Symmetric {
		return "symmetric"
	}
	return "cone"
}

func (n *simNode) streams() []string {
	if n.isTarget {
		return []string{
			proto.StreamSSH,
			proto.StreamSSHResume,
			proto.StreamPunch,
			proto.StreamRelay,
			proto.StreamDiag,
		}
	}
	return []string{
		proto.StreamSSH,
		proto.StreamPunch,
		proto.StreamRelay,
		proto.StreamDiag,
	}
}

func (n *simNode) connect(addr string) error {
	n.drop()

	cfg := &gossh.ClientConfig{
		User:            "tunn",
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(n.sshSigner)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	}
	cl, err := gossh.Dial("tcp", addr, cfg)
	if err != nil {
		return fmt.Errorf("node %s ssh dial: %w", n.name, err)
	}
	ch, chReqs, err := cl.OpenChannel("session", nil)
	if err != nil {
		_ = cl.Close()
		return fmt.Errorf("node %s open channel: %w", n.name, err)
	}
	go gossh.DiscardRequests(chReqs)
	ok, err := ch.SendRequest("subsystem", true, gossh.Marshal(struct{ Name string }{proto.Subsystem}))
	if err != nil || !ok {
		_ = ch.Close()
		_ = cl.Close()
		return fmt.Errorf("node %s subsystem %s: ok=%v err=%v", n.name, proto.Subsystem, ok, err)
	}

	ycfg := yamux.DefaultConfig()
	ycfg.LogOutput = io.Discard
	sess, err := yamux.Client(ch, ycfg)
	if err != nil {
		_ = ch.Close()
		_ = cl.Close()
		return fmt.Errorf("node %s yamux.Client: %w", n.name, err)
	}

	ctrlStream, err := sess.OpenStream()
	if err != nil {
		_ = sess.Close()
		_ = cl.Close()
		return fmt.Errorf("node %s open control stream: %w", n.name, err)
	}
	ctrl := proto.NewConn(ctrlStream)
	hello := proto.Msg{
		Type:       proto.TypeHello,
		Version:    proto.Version,
		HostKey:    n.hostPubStr,
		Platform:   "linux/amd64",
		Streams:    n.streams(),
		Candidates: n.candidates(),
		NAT:        n.natClass(),
	}
	if err := ctrl.Send(hello); err != nil {
		_ = sess.Close()
		_ = cl.Close()
		return fmt.Errorf("node %s send hello: %w", n.name, err)
	}
	w, err := ctrl.Recv()
	if err != nil || w.Type != proto.TypeWelcome {
		_ = sess.Close()
		_ = cl.Close()
		return fmt.Errorf("node %s welcome: msg=%+v err=%v", n.name, w, err)
	}
	n.setKeys(w.AuthorizedKeys)

	done := make(chan struct{})
	n.mu.Lock()
	n.sshClient = cl
	n.yamuxSess = sess
	n.done = done
	n.online = true
	n.mu.Unlock()

	go func() {
		defer close(done)
		// Handle control stream messages (TypeKeys revocation updates, TypeError)
		// until session ends, mirroring internal/node/relay.go.
		go func() {
			for {
				m, err := ctrl.Recv()
				if err != nil {
					return
				}
				switch m.Type {
				case proto.TypeKeys:
					n.setKeys(m.AuthorizedKeys)
				case proto.TypeError:
					_ = sess.Close()
					return
				}
			}
		}()
		for {
			st, err := sess.AcceptStream()
			if err != nil {
				return
			}
			go n.serveStream(st)
		}
	}()

	return nil
}

// setKeys mirrors internal/node/sshd.go innerServer.setKeys: it updates the
// authorized caller key set, rotates the direct listener's TLS ticket key when
// any key is removed, closes active/detached resumed sessions for revoked
// callers, and closes any active inner SSH server connections for revoked keys.
func (n *simNode) setKeys(lines []string) {
	keys := make(map[string]bool, len(lines))
	fps := make(map[string]bool, len(lines))
	for _, l := range lines {
		pk, _, _, _, err := gossh.ParseAuthorizedKey([]byte(l))
		if err != nil {
			continue
		}
		keys[string(pk.Marshal())] = true
		fps[gossh.FingerprintSHA256(pk)] = true
	}

	n.authMu.Lock()
	prevFps := n.authFps
	n.authKeys, n.authFps = keys, fps
	var revoked []*gossh.ServerConn
	for sc, fp := range n.sshConns {
		if !fps[fp] {
			revoked = append(revoked, sc)
		}
	}
	n.authMu.Unlock()

	removed := false
	for fp := range prevFps {
		if !fps[fp] {
			removed = true
			break
		}
	}
	if removed && n.ln != nil {
		n.ln.RotateTicketKey()
	}
	for fp := range prevFps {
		if !fps[fp] && n.ln != nil {
			n.ln.CloseResumeByOwner("ssh:" + fp)
		}
	}
	for _, sc := range revoked {
		_ = sc.Close()
	}
}

func (n *simNode) hasAuthorizedKey(pubStr string) bool {
	pk, _, _, _, err := gossh.ParseAuthorizedKey([]byte(pubStr))
	if err != nil {
		return false
	}
	fp := gossh.FingerprintSHA256(pk)
	n.authMu.RLock()
	ok := n.authFps[fp]
	n.authMu.RUnlock()
	return ok
}

// serveInnerSSH mirrors internal/node/sshd.go innerServer.serveConn: it runs an
// inner SSH handshake authenticating the caller against n.authKeys, tracks the
// active ServerConn under n.authMu (closing the revocation TOCTOU window),
// binds the resume session owner via AttachResumeOwner, and echoes on "session"
// channels.
func (n *simNode) serveInnerSSH(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(15 * time.Second))
	sc, chans, reqs, err := gossh.NewServerConn(c, n.sshCfg)
	if err != nil {
		return
	}
	_ = c.SetDeadline(time.Time{})
	defer sc.Close()

	fp := ""
	if sc.Permissions != nil {
		fp = sc.Permissions.Extensions["fp"]
	}
	n.authMu.Lock()
	ok := n.authFps[fp]
	if ok {
		n.sshConns[sc] = fp
	}
	n.authMu.Unlock()
	if !ok {
		return
	}
	defer func() {
		n.authMu.Lock()
		delete(n.sshConns, sc)
		n.authMu.Unlock()
	}()

	if n.ln != nil && fp != "" {
		n.ln.AttachResumeOwner(c, "ssh:"+fp)
	}

	go gossh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "session" {
			_ = nc.Reject(gossh.Prohibited, "unsupported channel type")
			continue
		}
		ch, creqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go gossh.DiscardRequests(creqs)
		go func(ch gossh.Channel) {
			defer ch.Close()
			_, _ = io.Copy(ch, ch)
		}(ch)
	}
}

func (n *simNode) serveStream(c net.Conn) {
	_ = c.SetReadDeadline(time.Now().Add(15 * time.Second))
	h, err := proto.ReadStreamHeader(c)
	_ = c.SetReadDeadline(time.Time{})
	if err != nil {
		_ = c.Close()
		return
	}
	switch h.Kind {
	case proto.StreamSSH:
		if n.isTarget && n.sim.opts.innerSSHAuth {
			n.serveInnerSSH(c)
			return
		}
		defer c.Close()
		_, _ = io.Copy(c, c)
	case proto.StreamSSHResume:
		n.ln.ServeResume(c)
	case proto.StreamPunch:
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		var req link.PunchReq
		if err := proto.ReadPunchLine(c, &req); err != nil {
			return
		}
		_ = c.SetReadDeadline(time.Time{})
		resp := n.ln.HandlePunch(n.sim.ctx, req)
		if resp.OK && resp.HostKey == "" {
			resp.HostKey = n.hostPubStr
		}
		resp.Candidates = n.candidates()
		if err := proto.WritePunchLine(c, resp); err != nil {
			n.ln.StopSpray(req.Token)
		}
	case proto.StreamRelay:
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		var ctrl link.RelayControl
		if err := proto.ReadRelayLine(c, &ctrl); err != nil {
			return
		}
		_ = c.SetReadDeadline(time.Time{})
		resp, cleanup := n.ln.HandleRelay(n.sim.ctx, ctrl)
		if err := proto.WriteRelayLine(c, resp); err != nil {
			if cleanup != nil {
				cleanup()
			}
		}
	default:
		_ = c.Close()
	}
}

func (n *simNode) drop() {
	n.mu.Lock()
	sess := n.yamuxSess
	cl := n.sshClient
	done := n.done
	n.yamuxSess = nil
	n.sshClient = nil
	n.done = nil
	n.mu.Unlock()

	if sess != nil {
		_ = sess.Close()
	}
	if cl != nil {
		_ = cl.Close()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
}

func (n *simNode) isMarkedOnline() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.online
}

func (n *simNode) setMarkedOnline(v bool) {
	n.mu.Lock()
	n.online = v
	n.mu.Unlock()
}

// ── Real-Server Control-Plane Simulator ─────────────────────────────────────

type serverSim struct {
	t      *testing.T
	opts   simOptions
	ctx    context.Context
	cancel context.CancelFunc

	dir         string
	hostKeyPath string
	roomsDir    string
	addr        string

	srvMu sync.Mutex
	srv   *server.Server
	srvLn net.Listener

	roomID      string
	adminSigner gossh.Signer
	adminPubStr string

	wan           *natlab.WAN
	stunPrimary   netip.AddrPort
	stunSecondary netip.AddrPort

	nodes     map[string]*simNode
	nodeOrder []string

	pool   *relayssh.RelayPool
	logBuf syncBuffer

	mu              sync.Mutex
	clientEPs       []*natlab.Endpoint
	clientPeerImp   map[netip.AddrPort]natlab.Impairment
	peerToClientImp map[*natlab.Endpoint]natlab.Impairment
	probeChs        []chan struct{}
	netChangeSubs   []chan link.NetChange
	routes          []link.Route
	linkStates      []bool
	reconnects      []link.ReconnectStatus
	routeNotify     chan struct{}
}

func newServerSim(t *testing.T, opts simOptions) *serverSim {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())

	dir := t.TempDir()
	s := &serverSim{
		t:               t,
		opts:            opts,
		ctx:             ctx,
		cancel:          cancel,
		dir:             dir,
		hostKeyPath:     filepath.Join(dir, "host_ed25519"),
		roomsDir:        filepath.Join(dir, "rooms"),
		wan:             natlab.New(opts.seed),
		nodes:           make(map[string]*simNode),
		pool:            &relayssh.RelayPool{},
		clientPeerImp:   make(map[netip.AddrPort]natlab.Impairment),
		peerToClientImp: make(map[*natlab.Endpoint]natlab.Impairment),
		routeNotify:     make(chan struct{}, 128),
	}

	s.stunPrimary = s.wan.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 10}))
	s.stunSecondary = s.wan.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 11}))

	// Start real internal/server.Server backed by on-disk RoomsDir so restarts
	// preserve the room and all node/device identities.
	srv, ln, addr := s.startServerLocked("127.0.0.1:0")
	s.srv = srv
	s.srvLn = ln
	s.addr = addr

	// Create room with a throwaway Ed25519 admin/caller key.
	s.adminSigner, s.adminPubStr = mintSSHSigner(t)
	room, err := s.srv.Mesh.Store.CreateRoom(s.adminPubStr)
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	s.roomID = room.ID

	// Provision and connect target node.
	targetNode := s.addNode("target", true, opts.targetNAT, opts.directLatency)
	if err := targetNode.connect(s.addr); err != nil {
		t.Fatalf("connect target: %v", err)
	}
	s.waitNodeOnline("target", true, 5*time.Second)

	// Provision and connect peer-relay nodes (staggered slightly so Since order
	// is deterministic: peer-relay-1 before peer-relay-2).
	for i := 0; i < opts.numPeerRelays; i++ {
		if i > 0 {
			time.Sleep(5 * time.Millisecond)
		}
		name := fmt.Sprintf("peer-relay-%d", i+1)
		pr := s.addNode(name, false, natlab.Public, opts.peerRelayLatency)
		if err := pr.connect(s.addr); err != nil {
			t.Fatalf("connect %s: %v", name, err)
		}
		s.waitNodeOnline(name, true, 5*time.Second)
	}

	s.SetDirectImpairment(natlab.Impairment{Latency: opts.directLatency})
	for _, name := range s.nodeOrder {
		if name != "target" {
			s.SetPeerRelayImpairment(name, natlab.Impairment{Latency: opts.peerRelayLatency})
		}
	}

	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("serversim logs:\n%s", s.logBuf.String())
		}
		cancel()
		_ = s.pool.Close()
		for _, name := range s.nodeOrder {
			n := s.nodes[name]
			n.drop()
			_ = n.ln.Close()
			_ = n.ep.Close()
		}
		s.mu.Lock()
		eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
		s.mu.Unlock()
		for _, ep := range eps {
			_ = ep.Close()
		}
		s.srvMu.Lock()
		if s.srvLn != nil {
			_ = s.srvLn.Close()
		}
		if s.srv != nil {
			_ = s.srv.Close()
		}
		s.srvMu.Unlock()
	})

	return s
}

func (s *serverSim) startServerLocked(bindAddr string) (*server.Server, net.Listener, string) {
	s.t.Helper()
	srv, err := server.New(server.Config{
		HostKeyPath: s.hostKeyPath,
		RoomsDir:    s.roomsDir,
		Public:      "tunn.sh",
	})
	if err != nil {
		s.t.Fatalf("server.New: %v", err)
	}

	var ln net.Listener
	deadline := time.Now().Add(2 * time.Second)
	for {
		ln, err = net.Listen("tcp", bindAddr)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = srv.Close()
			s.t.Fatalf("net.Listen(%s): %v", bindAddr, err)
		}
		time.Sleep(15 * time.Millisecond)
	}

	go func() { _ = srv.SSH.Serve(ln) }()
	return srv, ln, ln.Addr().String()
}

func (s *serverSim) addNode(name string, isTarget bool, natKind natlab.NATKind, latency time.Duration) *simNode {
	s.t.Helper()
	sshSigner, sshPubStr := mintSSHSigner(s.t)
	if _, err := s.srv.Mesh.AddNode(s.roomID, sshPubStr, name); err != nil {
		s.t.Fatalf("AddNode(%s): %v", name, err)
	}

	hostPub, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		s.t.Fatalf("generate host key %s: %v", name, err)
	}
	hostSigner, err := gossh.NewSignerFromKey(hostPriv)
	if err != nil {
		s.t.Fatalf("ssh host signer %s: %v", name, err)
	}
	sshHostPub, err := gossh.NewPublicKey(hostPub)
	if err != nil {
		s.t.Fatalf("ssh host pubkey %s: %v", name, err)
	}
	hostPubStr := strings.TrimSpace(string(gossh.MarshalAuthorizedKey(sshHostPub)))

	ep := s.wan.Add(name, natKind)
	ep.SetImpairment(natlab.Impairment{Latency: latency})

	var n *simNode
	lnCfg := listener.Config{
		HostKey:        hostPriv,
		StunPrimary:    "off",
		DisableMDNS:    true,
		DisableExit:    true,
		ResumeGraceTTL: s.opts.resumeGraceTTL,
		ListenUDP:      func(string, string) (net.PacketConn, error) { return ep, nil },
		Log:            io.Discard,
	}
	if isTarget {
		lnCfg.OnStream = func(_ context.Context, c net.Conn) {
			if s.opts.innerSSHAuth {
				n.serveInnerSSH(c)
				return
			}
			defer c.Close()
			if n != nil && n.ln != nil {
				n.ln.AttachResumeOwner(c, "sim-caller")
			}
			_, _ = io.Copy(c, c)
		}
	} else {
		lnCfg.DisableResume = true
	}

	ln, err := listener.New(lnCfg)
	if err != nil {
		s.t.Fatalf("listener.New(%s): %v", name, err)
	}
	n = &simNode{
		sim:        s,
		name:       name,
		isTarget:   isTarget,
		sshSigner:  sshSigner,
		sshPubStr:  sshPubStr,
		hostPriv:   hostPriv,
		hostSigner: hostSigner,
		hostPubStr: hostPubStr,
		ep:         ep,
		ln:         ln,
		authKeys:   make(map[string]bool),
		authFps:    make(map[string]bool),
		sshConns:   make(map[*gossh.ServerConn]string),
	}
	n.sshCfg = &gossh.ServerConfig{
		ServerVersion: "SSH-2.0-tunn.sh-sim-node",
		PublicKeyCallback: func(_ gossh.ConnMetadata, key gossh.PublicKey) (*gossh.Permissions, error) {
			n.authMu.RLock()
			ok := n.authKeys[string(key.Marshal())]
			n.authMu.RUnlock()
			if !ok {
				return nil, fmt.Errorf("key not authorized for node %s", name)
			}
			return &gossh.Permissions{Extensions: map[string]string{
				"fp": gossh.FingerprintSHA256(key),
			}}, nil
		},
	}
	n.sshCfg.AddHostKey(hostSigner)
	go ln.Start(s.ctx)

	s.nodes[name] = n
	s.nodeOrder = append(s.nodeOrder, name)
	return n
}

func (s *serverSim) isNodeOnline(name string) bool {
	s.srvMu.Lock()
	srv := s.srv
	s.srvMu.Unlock()
	if srv == nil {
		return false
	}
	for _, info := range srv.Mesh.Online(s.roomID) {
		if info.Name == name {
			return true
		}
	}
	return false
}

func (s *serverSim) waitNodeOnline(name string, want bool, timeout time.Duration) {
	s.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if s.isNodeOnline(name) == want {
			return
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("timed out waiting for node %q online=%v", name, want)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// RestartServer cleanly closes the current server.Server, starts a new
// server.Server on the exact same host:port with the same host key and store,
// and reconnects all nodes that were marked online.
func (s *serverSim) RestartServer() {
	s.t.Helper()
	var toReconnect []*simNode
	for _, name := range s.nodeOrder {
		n := s.nodes[name]
		if n.isMarkedOnline() {
			toReconnect = append(toReconnect, n)
		}
	}

	for _, n := range toReconnect {
		n.drop()
	}

	s.srvMu.Lock()
	oldLn := s.srvLn
	oldSrv := s.srv
	s.srvLn = nil
	s.srv = nil
	s.srvMu.Unlock()

	if oldLn != nil {
		_ = oldLn.Close()
	}
	if oldSrv != nil {
		_ = oldSrv.Close()
	}

	s.srvMu.Lock()
	srv, ln, addr := s.startServerLocked(s.addr)
	s.srv = srv
	s.srvLn = ln
	s.addr = addr
	s.srvMu.Unlock()

	for _, n := range toReconnect {
		if err := n.connect(s.addr); err != nil {
			s.t.Fatalf("reconnect %s after server restart: %v", n.name, err)
		}
		s.waitNodeOnline(n.name, true, 5*time.Second)
	}
}

// DropNode abruptly drops a node's SSH connection to internal/server and waits
// for real server-side node eviction.
func (s *serverSim) DropNode(name string) {
	s.t.Helper()
	n, ok := s.nodes[name]
	if !ok {
		s.t.Fatalf("unknown node %q", name)
	}
	n.setMarkedOnline(false)
	n.drop()
	s.waitNodeOnline(name, false, 5*time.Second)
}

// ReconnectNode reconnects a previously dropped node to internal/server and
// waits until it is online again.
func (s *serverSim) ReconnectNode(name string) {
	s.t.Helper()
	n, ok := s.nodes[name]
	if !ok {
		s.t.Fatalf("unknown node %q", name)
	}
	if err := n.connect(s.addr); err != nil {
		s.t.Fatalf("reconnect node %s: %v", name, err)
	}
	s.waitNodeOnline(name, true, 5*time.Second)
}

func (s *serverSim) listenClientUDP(clientName string) func(string, string) (net.PacketConn, error) {
	return func(_, _ string) (net.PacketConn, error) {
		s.mu.Lock()
		id := len(s.clientEPs) + 1
		ep := s.wan.Add(fmt.Sprintf("%s-%d", clientName, id), s.opts.callerNAT)
		ep.SetImpairment(natlab.Impairment{Latency: s.opts.directLatency})
		for peer, imp := range s.clientPeerImp {
			ep.SetPeerImpairment(peer, imp)
		}
		clientAddr := ep.PublicAddr()
		for peerEP, imp := range s.peerToClientImp {
			peerEP.SetPeerImpairment(clientAddr, imp)
		}
		s.clientEPs = append(s.clientEPs, ep)
		s.mu.Unlock()
		return ep, nil
	}
}

// DialClient dials "target.tunn" through the real internal/server using a real
// relayssh.RelayClient and dial.Dial over natlab.WAN as the room admin.
func (s *serverSim) DialClient(ctx context.Context, name string) (net.Conn, error) {
	return s.DialClientAs(ctx, name, s.adminSigner, s.pool, nil)
}

// DialClientAs dials "target.tunn" as the caller identified by signer, using
// pool for central-relay SSH reuse and invoking onRoute (in addition to the
// simulator-wide route log) when routes change.
func (s *serverSim) DialClientAs(ctx context.Context, name string, signer gossh.Signer, pool *relayssh.RelayPool, onRoute func(link.Route)) (net.Conn, error) {
	rc := relayssh.NewRelayClient(relayssh.RelayClientConfig{
		Relay:   s.addr,
		User:    "tunn",
		Target:  "target.tunn",
		Signer:  signer,
		HostKey: gossh.InsecureIgnoreHostKey(),
		Pool:    pool,
	})

	probeCh := make(chan struct{}, 16)
	s.mu.Lock()
	s.probeChs = append(s.probeChs, probeCh)
	s.mu.Unlock()

	return dial.Dial(ctx, dial.Config{
		Relay:                 s.addr,
		Target:                "target.tunn",
		StunPrimary:           s.stunPrimary.String(),
		StunSecondary:         s.stunSecondary.String(),
		DisableMDNS:           true,
		DisableNATCache:       true,
		DisablePeerCache:      true,
		DisableRelayFirst:     s.opts.disableRelayFirst,
		DisablePeerRelay:      s.opts.disablePeerRelay,
		Debug:                 true,
		Log:                   &s.logBuf,
		HeadStart:             s.opts.headStart,
		WanWindow:             s.opts.wanWindow,
		PeerRelayWindow:       s.opts.peerRelayWindow,
		UpgradeDelay:          s.opts.upgradeDelay,
		UpgradeWindow:         s.opts.upgradeWindow,
		UpgradeCooldown:       s.opts.upgradeCooldown,
		UpgradeBackoff:        s.opts.upgradeBackoff,
		DegradeCheckInterval:  s.opts.degradeCheckInterval,
		DegradeConfirmDelay:   s.opts.degradeConfirmDelay,
		DegradeBackoff:        s.opts.degradeBackoff,
		PingInterval:          s.opts.pingInterval,
		ActiveMigrateTimeout:  s.opts.activeMigrateTimeout,
		ActiveMigrateCooldown: s.opts.activeMigrateCooldown,
		CarryoverSwapDelay:    s.opts.carryoverSwapDelay,
		ListenUDP:             s.listenClientUDP(name),
		RelayTransport:        rc,
		Probe:                 probeCh,
		Subscribe: func(subCtx context.Context) (<-chan link.NetChange, func()) {
			ch := make(chan link.NetChange, 16)
			s.mu.Lock()
			s.netChangeSubs = append(s.netChangeSubs, ch)
			s.mu.Unlock()
			var once sync.Once
			unsub := func() {
				once.Do(func() {
					s.mu.Lock()
					for i, c := range s.netChangeSubs {
						if c == ch {
							s.netChangeSubs = append(s.netChangeSubs[:i], s.netChangeSubs[i+1:]...)
							break
						}
					}
					s.mu.Unlock()
					close(ch)
				})
			}
			go func() {
				<-subCtx.Done()
				unsub()
			}()
			return ch, unsub
		},
		OnRoute: func(rt link.Route) {
			s.mu.Lock()
			s.routes = append(s.routes, rt)
			s.mu.Unlock()
			select {
			case s.routeNotify <- struct{}{}:
			default:
			}
			if onRoute != nil {
				onRoute(rt)
			}
		},
		OnLink: func(up bool) {
			s.mu.Lock()
			s.linkStates = append(s.linkStates, up)
			s.mu.Unlock()
		},
		OnReconnect: func(st link.ReconnectStatus) {
			s.mu.Lock()
			s.reconnects = append(s.reconnects, st)
			s.mu.Unlock()
		},
	})
}

func (s *serverSim) SetDirectImpairment(imp natlab.Impairment) {
	target := s.nodes["target"]
	if target == nil {
		return
	}
	targetAddr := target.ep.PublicAddr()
	s.mu.Lock()
	s.clientPeerImp[targetAddr] = imp
	s.peerToClientImp[target.ep] = imp
	for _, ep := range s.clientEPs {
		ep.SetPeerImpairment(targetAddr, imp)
		target.ep.SetPeerImpairment(ep.PublicAddr(), imp)
	}
	s.mu.Unlock()
}

func (s *serverSim) BlackholeDirect(on bool) {
	if on {
		s.SetDirectImpairment(natlab.Impairment{LossRate: 1.0})
	} else {
		s.SetDirectImpairment(natlab.Impairment{Latency: s.opts.directLatency})
	}
}

func (s *serverSim) SetPeerRelayImpairment(name string, imp natlab.Impairment) {
	pr := s.nodes[name]
	if pr == nil {
		return
	}
	prAddr := pr.ep.PublicAddr()
	target := s.nodes["target"]
	s.mu.Lock()
	s.clientPeerImp[prAddr] = imp
	s.peerToClientImp[pr.ep] = imp
	for _, ep := range s.clientEPs {
		ep.SetPeerImpairment(prAddr, imp)
		pr.ep.SetPeerImpairment(ep.PublicAddr(), imp)
	}
	s.mu.Unlock()
	if target != nil {
		pr.ep.SetPeerImpairment(target.ep.PublicAddr(), imp)
		target.ep.SetPeerImpairment(prAddr, imp)
	}
}

// Roam simulates a caller network change: rebinds every client UDP endpoint on
// natlab.WAN, notifies all subscribed dialers, and triggers upgrade probes.
func (s *serverSim) Roam() {
	s.mu.Lock()
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	for _, ep := range eps {
		ep.Rebind()
		clientAddr := ep.PublicAddr()
		for peerEP, imp := range s.peerToClientImp {
			peerEP.SetPeerImpairment(clientAddr, imp)
		}
	}
	subs := append([]chan link.NetChange(nil), s.netChangeSubs...)
	probes := append([]chan struct{}(nil), s.probeChs...)
	s.mu.Unlock()

	for _, ch := range subs {
		select {
		case ch <- link.NetChange{Reason: "sim-roam"}:
		default:
		}
	}
	for _, p := range probes {
		select {
		case p <- struct{}{}:
		default:
		}
	}
}

func (s *serverSim) RouteHistory() []link.Route {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.routes)
}

func (s *serverSim) WaitForRoute(timeout time.Duration, afterIdx int, wantKinds ...string) (link.Route, bool) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		s.mu.Lock()
		for i := afterIdx; i < len(s.routes); i++ {
			rt := s.routes[i]
			if slices.Contains(wantKinds, rt.Kind) {
				s.mu.Unlock()
				return rt, true
			}
		}
		s.mu.Unlock()
		select {
		case <-s.routeNotify:
		case <-deadline.C:
			return link.Route{}, false
		}
	}
}

func (s *serverSim) ActivePeerRelay() string {
	stats := s.wan.Stats()
	bestName := ""
	var bestPkts uint64
	for _, name := range s.nodeOrder {
		if name == "target" {
			continue
		}
		addr := s.nodes[name].ep.PublicAddr()
		var pkts uint64
		for k, v := range stats {
			if k.Dst == addr || k.Src == addr {
				pkts += v.DeliveredPackets
			}
		}
		if pkts > bestPkts {
			bestPkts = pkts
			bestName = name
		}
	}
	return bestName
}

// ── Bidirectional Byte-Integrity Framed Stream Driver ───────────────────────

var frameMagic = [4]byte{'T', 'N', 'S', 'V'}

const (
	frameHeaderLen  = 4 + 8 + 4 // magic(4) + seq(8) + len(4)
	frameTrailerLen = 4         // crc32(4)
)

func encodeFrame(seq uint64, payload []byte) []byte {
	buf := make([]byte, frameHeaderLen+len(payload)+frameTrailerLen)
	copy(buf[0:4], frameMagic[:])
	binary.BigEndian.PutUint64(buf[4:12], seq)
	binary.BigEndian.PutUint32(buf[12:16], uint32(len(payload)))
	copy(buf[16:16+len(payload)], payload)
	sum := crc32.ChecksumIEEE(buf[0 : 16+len(payload)])
	binary.BigEndian.PutUint32(buf[16+len(payload):], sum)
	return buf
}

func makeDeterministicPayload(seq uint64, size int) []byte {
	b := make([]byte, size)
	x := seq*6364136223846793005 + 1442695040888963407
	for i := range b {
		x ^= x << 13
		x ^= x >> 7
		x ^= x << 17
		b[i] = byte(x)
	}
	return b
}

type streamDriver struct {
	conn net.Conn

	mu           sync.Mutex
	nextSendSeq  uint64
	nextRecvSeq  uint64
	bytesEchoed  uint64
	lastAckAt    time.Time
	integrityErr error
	readErr      error
	ackNotify    chan struct{}

	stopCh   chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
	started  bool
	writeMu  sync.Mutex
}

func newStreamDriver(conn net.Conn) *streamDriver {
	return &streamDriver{
		conn:      conn,
		lastAckAt: time.Now(),
		ackNotify: make(chan struct{}, 64),
		stopCh:    make(chan struct{}),
	}
}

func (d *streamDriver) StartReader() {
	d.mu.Lock()
	if d.started {
		d.mu.Unlock()
		return
	}
	d.started = true
	d.mu.Unlock()

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		hdr := make([]byte, frameHeaderLen)
		for {
			if _, err := io.ReadFull(d.conn, hdr); err != nil {
				d.recordReadErr(err)
				return
			}
			if !bytes.Equal(hdr[0:4], frameMagic[:]) {
				d.recordIntegrityErr(fmt.Errorf("frame magic mismatch: got %x want %x", hdr[0:4], frameMagic[:]))
				return
			}
			seq := binary.BigEndian.Uint64(hdr[4:12])
			plen := binary.BigEndian.Uint32(hdr[12:16])
			if plen > 1<<20 {
				d.recordIntegrityErr(fmt.Errorf("frame seq=%d implausible payload len=%d", seq, plen))
				return
			}
			body := make([]byte, int(plen)+frameTrailerLen)
			if _, err := io.ReadFull(d.conn, body); err != nil {
				d.recordReadErr(err)
				return
			}
			payload := body[:plen]
			gotCRC := binary.BigEndian.Uint32(body[plen:])
			h := crc32.NewIEEE()
			_, _ = h.Write(hdr)
			_, _ = h.Write(payload)
			if wantCRC := h.Sum32(); gotCRC != wantCRC {
				d.recordIntegrityErr(fmt.Errorf("frame seq=%d crc32 mismatch: got %08x want %08x", seq, gotCRC, wantCRC))
				return
			}

			d.mu.Lock()
			wantSeq := d.nextRecvSeq
			if seq != wantSeq {
				d.mu.Unlock()
				d.recordIntegrityErr(fmt.Errorf("frame sequence mismatch: got seq=%d want seq=%d", seq, wantSeq))
				return
			}
			wantPayload := makeDeterministicPayload(seq, int(plen))
			if !bytes.Equal(payload, wantPayload) {
				d.mu.Unlock()
				d.recordIntegrityErr(fmt.Errorf("frame seq=%d payload byte corruption", seq))
				return
			}
			d.nextRecvSeq++
			d.bytesEchoed += uint64(frameHeaderLen + int(plen) + frameTrailerLen)
			d.lastAckAt = time.Now()
			d.mu.Unlock()
			select {
			case d.ackNotify <- struct{}{}:
			default:
			}
		}
	}()
}

func (d *streamDriver) recordIntegrityErr(err error) {
	d.mu.Lock()
	if d.integrityErr == nil {
		d.integrityErr = err
	}
	d.mu.Unlock()
	select {
	case d.ackNotify <- struct{}{}:
	default:
	}
}

func (d *streamDriver) recordReadErr(err error) {
	d.mu.Lock()
	if d.readErr == nil {
		d.readErr = err
	}
	d.mu.Unlock()
}

func (d *streamDriver) ReadErr() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.readErr
}

func (d *streamDriver) IntegrityErr() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.integrityErr
}

func (d *streamDriver) Stats() (sent, acked, bytesEchoed uint64, lastAck time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.nextSendSeq, d.nextRecvSeq, d.bytesEchoed, d.lastAckAt
}

func (d *streamDriver) SendFrame(payloadSize int) (uint64, error) {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	d.mu.Lock()
	seq := d.nextSendSeq
	d.nextSendSeq++
	d.mu.Unlock()
	frame := encodeFrame(seq, makeDeterministicPayload(seq, payloadSize))
	_, err := d.conn.Write(frame)
	return seq, err
}

func (d *streamDriver) SendBurst(count, payloadSize int, timeout time.Duration) error {
	d.StartReader()
	_, startAcked, _, _ := d.Stats()
	for i := 0; i < count; i++ {
		if _, err := d.SendFrame(payloadSize); err != nil {
			return fmt.Errorf("send frame %d: %w", i, err)
		}
	}
	return d.WaitAcked(startAcked+uint64(count), timeout)
}

func (d *streamDriver) WaitAcked(targetCount uint64, timeout time.Duration) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		d.mu.Lock()
		err := d.integrityErr
		acked := d.nextRecvSeq
		d.mu.Unlock()
		if err != nil {
			return err
		}
		if acked >= targetCount {
			return nil
		}
		select {
		case <-d.ackNotify:
		case <-deadline.C:
			d.mu.Lock()
			sent := d.nextSendSeq
			acked = d.nextRecvSeq
			err = d.integrityErr
			d.mu.Unlock()
			if err != nil {
				return err
			}
			return fmt.Errorf("timed out after %s waiting for acked>=%d (sent=%d acked=%d)", timeout, targetCount, sent, acked)
		}
	}
}

func (d *streamDriver) Close() {
	d.stopOnce.Do(func() {
		close(d.stopCh)
	})
}

func (d *streamDriver) WaitReader() {
	d.wg.Wait()
}

// ── Shared Helpers ──────────────────────────────────────────────────────────

func mintSSHSigner(t *testing.T) (gossh.Signer, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	signer, err := gossh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("ssh.NewSignerFromKey: %v", err)
	}
	return signer, store.KeyString(signer.PublicKey())
}

func srflxCand(ap netip.AddrPort) link.Candidate {
	return link.Candidate{Type: "srflx", Host: ap.Addr().String(), Port: int(ap.Port())}
}

func hostCand(ap netip.AddrPort) link.Candidate {
	return link.Candidate{Type: "host", Host: ap.Addr().String(), Port: int(ap.Port())}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
