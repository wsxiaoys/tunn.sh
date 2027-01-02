package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"tunn.sh/internal/prefs"
	"tunn.sh/internal/server"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/stun"
	"tunn.sh/pkg/ext"
)

// localSTUN is a minimal in-process RFC 5389 Binding responder on 127.0.0.1:0
// so clients can gather a loopback srflx candidate (and exercise Relay-First
// WAN punch + carryover) without touching any external STUN server.
type localSTUN struct {
	pc        *net.UDPConn
	closeOnce sync.Once
	wg        sync.WaitGroup
}

func startLocalSTUN() (*localSTUN, error) {
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		return nil, fmt.Errorf("local stun listen: %w", err)
	}
	s := &localSTUN{pc: pc}
	s.wg.Add(1)
	go s.serve()
	return s, nil
}

func (s *localSTUN) Addr() string {
	return s.pc.LocalAddr().String()
}

func (s *localSTUN) Close() error {
	var err error
	s.closeOnce.Do(func() {
		err = s.pc.Close()
		s.wg.Wait()
	})
	return err
}

func (s *localSTUN) serve() {
	defer s.wg.Done()
	buf := make([]byte, 1500)
	for {
		n, addr, err := s.pc.ReadFromUDPAddrPort(buf)
		if err != nil {
			return
		}
		msg, err := stun.Decode(buf[:n])
		if err != nil || msg.Type != stun.BindingRequest {
			continue
		}
		mapped := netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())
		resp := stun.EncodeBindingResponse(msg.TransactionID, mapped)
		_, _ = s.pc.WriteToUDPAddrPort(resp, addr)
	}
}

// relayServer wraps the in-process tunn.sh relay so qaharness can stop and
// restart it on the same Addr/HostKeyPath/RoomsDir via POST /relay/restart.
type relayServer struct {
	restartMu sync.Mutex
	mu        sync.Mutex
	cfg       server.Config
	srv       *server.Server
	done      chan error
}

func startRelayServer(cfg server.Config) (*relayServer, error) {
	r := &relayServer{cfg: cfg}
	if err := r.startLocked(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *relayServer) startLocked() error {
	srv, err := server.New(r.cfg)
	if err != nil {
		return fmt.Errorf("server.New: %w", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- srv.SSH.ListenAndServe()
	}()
	if err := waitTCP(r.cfg.Addr, 10*time.Second); err != nil {
		_ = srv.Close()
		return fmt.Errorf("relay did not start: %w", err)
	}
	r.srv = srv
	r.done = done
	return nil
}

func (r *relayServer) Current() *server.Server {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.srv
}

func (r *relayServer) Close() {
	r.mu.Lock()
	srv := r.srv
	done := r.done
	r.srv = nil
	r.done = nil
	r.mu.Unlock()
	if srv != nil {
		_ = srv.Close()
		if done != nil {
			select {
			case <-done:
			case <-time.After(3 * time.Second):
			}
		}
	}
}

func (r *relayServer) Restart(roomID, nodeName string, waitTimeout time.Duration) error {
	r.restartMu.Lock()
	defer r.restartMu.Unlock()

	r.mu.Lock()
	oldSrv := r.srv
	oldDone := r.done
	r.srv = nil
	r.done = nil
	r.mu.Unlock()
	if oldSrv != nil {
		_ = oldSrv.Close()
	}

	if oldDone != nil {
		select {
		case <-oldDone:
		case <-time.After(3 * time.Second):
		}
	}

	time.Sleep(250 * time.Millisecond)

	r.mu.Lock()
	if err := r.startLocked(); err != nil {
		r.mu.Unlock()
		return err
	}
	newSrv := r.srv
	r.mu.Unlock()

	if roomID != "" && nodeName != "" {
		if _, err := waitNodeOnline(newSrv, roomID, nodeName, waitTimeout); err != nil {
			return err
		}
	}
	return nil
}

// managedNode wraps a `tunn _daemon` subprocess so qaharness can restart the
// primary node or lazily spawn auxiliary nodes (WAN srflx node, peer-relay
// helper node) over the FaultCtrlURL HTTP API.
type managedNode struct {
	mu             sync.Mutex
	name           string
	tunnBin        string
	tunnAppBin     string
	relayAddr      string
	shellCmd       string
	peerRelay      bool
	stunAddr       string
	directPrefix   string // "" or "srflx:"
	udpProxy       *UDPFaultProxy
	relay          *relayServer
	roomID         string
	scratchDir     string
	logPath        string
	logFile        *os.File
	tunnAppLogPath string
	tunnAppLogFile *os.File
	nodeKey        string
	nodeSSHConf    string
	nodeState      string
	mux            *isolatedMuxer
	extraEnv       []string

	cmd            *exec.Cmd
	done           chan error
	stopped        bool
	exitDesc       string
	hostKey        string
	tunnAppCmd     *exec.Cmd
	tunnAppDone    chan error
	tunnAppStopped bool
}

type managedNodeConfig struct {
	Name           string
	TunnBin        string
	TunnAppBin     string
	RelayAddr      string
	ShellCmd       string
	PeerRelay      bool
	StunAddr       string
	DirectPrefix   string
	UDPProxy       *UDPFaultProxy
	Relay          *relayServer
	RoomID         string
	ScratchDir     string
	LogPath        string
	TunnAppLogPath string
	Mux            *isolatedMuxer
	ExtraEnv       []string
}

func newManagedNode(cfg managedNodeConfig) (*managedNode, error) {
	nodeDir := filepath.Join(cfg.ScratchDir, "node-"+cfg.Name)
	if err := os.MkdirAll(nodeDir, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir node dir: %w", err)
	}
	nodeKey := filepath.Join(nodeDir, "node_ed25519")
	if err := genSSHKey(nodeKey, cfg.Name+"@qa"); err != nil {
		return nil, fmt.Errorf("gen node key %s: %w", cfg.Name, err)
	}
	nodePub, err := os.ReadFile(nodeKey + ".pub")
	if err != nil {
		return nil, fmt.Errorf("read node pub %s: %w", cfg.Name, err)
	}
	if _, err := cfg.Relay.Current().Mesh.AddNode(cfg.RoomID, string(trimBytes(nodePub)), cfg.Name); err != nil {
		return nil, fmt.Errorf("AddNode %s: %w", cfg.Name, err)
	}

	nodeSSHConf := filepath.Join(nodeDir, "node-ssh-config")
	sshCfgBody := "Host *\n" +
		"  IdentityFile " + nodeKey + "\n" +
		"  IdentitiesOnly yes\n" +
		"  StrictHostKeyChecking no\n" +
		"  UserKnownHostsFile /dev/null\n" +
		"  LogLevel ERROR\n" +
		"  BatchMode yes\n" +
		"  ConnectTimeout 10\n"
	if err := os.WriteFile(nodeSSHConf, []byte(sshCfgBody), 0o600); err != nil {
		return nil, fmt.Errorf("write node ssh config %s: %w", cfg.Name, err)
	}

	stateDir := filepath.Join(nodeDir, "state")
	for _, sub := range []string{"home", "cfg", "cache", "state", "data", "rt"} {
		if err := os.MkdirAll(filepath.Join(nodeDir, sub), 0o700); err != nil {
			return nil, fmt.Errorf("mkdir node %s %s: %w", cfg.Name, sub, err)
		}
	}

	logFile, err := os.OpenFile(cfg.LogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", cfg.LogPath, err)
	}
	var tunnAppLogFile *os.File
	if cfg.TunnAppLogPath != "" {
		tunnAppLogFile, err = os.OpenFile(cfg.TunnAppLogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			_ = logFile.Close()
			return nil, fmt.Errorf("open %s: %w", cfg.TunnAppLogPath, err)
		}
	}

	return &managedNode{
		name:           cfg.Name,
		tunnBin:        cfg.TunnBin,
		tunnAppBin:     cfg.TunnAppBin,
		relayAddr:      cfg.RelayAddr,
		shellCmd:       cfg.ShellCmd,
		peerRelay:      cfg.PeerRelay,
		stunAddr:       cfg.StunAddr,
		directPrefix:   cfg.DirectPrefix,
		udpProxy:       cfg.UDPProxy,
		relay:          cfg.Relay,
		roomID:         cfg.RoomID,
		scratchDir:     nodeDir,
		logPath:        cfg.LogPath,
		logFile:        logFile,
		tunnAppLogPath: cfg.TunnAppLogPath,
		tunnAppLogFile: tunnAppLogFile,
		nodeKey:        nodeKey,
		nodeSSHConf:    nodeSSHConf,
		nodeState:      stateDir,
		mux:            cfg.Mux,
		extraEnv:       append([]string(nil), cfg.ExtraEnv...),
	}, nil
}

func trimBytes(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r' || b[len(b)-1] == ' ') {
		b = b[:len(b)-1]
	}
	return b
}

func (m *managedNode) Start() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.startLocked()
}

func lookupEnv(env []string, key string) string {
	prefix := key + "="
	var val string
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			val = kv[len(prefix):]
		}
	}
	return val
}

func (m *managedNode) env(baseEnv []string) []string {
	nodePath := lookupEnv(baseEnv, "PATH")
	var extraEnv, stripPrefixes []string
	if m.mux != nil {
		if m.mux.ExtraPath != "" {
			if nodePath != "" {
				nodePath = m.mux.ExtraPath + ":" + nodePath
			} else {
				nodePath = m.mux.ExtraPath
			}
		}
		extraEnv = m.mux.Env
		stripPrefixes = m.mux.StripEnvPrefixes
	}
	stunEnv := "off"
	if m.stunAddr != "" {
		stunEnv = m.stunAddr
	}
	stateDir := m.nodeState
	if stateDir == "" {
		stateDir = filepath.Join(m.scratchDir, "state")
	}
	overrides := []string{
		"HOME=" + filepath.Join(m.scratchDir, "home"),
		"XDG_CONFIG_HOME=" + filepath.Join(m.scratchDir, "cfg"),
		"XDG_CACHE_HOME=" + filepath.Join(m.scratchDir, "cache"),
		"XDG_STATE_HOME=" + stateDir,
		"XDG_DATA_HOME=" + filepath.Join(m.scratchDir, "data"),
		"XDG_RUNTIME_DIR=" + filepath.Join(m.scratchDir, "rt"),
		"PATH=" + nodePath,
		"TUNN_SSH=ssh -F " + m.nodeSSHConf,
		"TUNN_CONFIG=" + filepath.Join(m.scratchDir, "cfg"),
		"TUNN_CACHE=" + filepath.Join(m.scratchDir, "cache"),
		"TUNN_STATE=" + stateDir,
		"TUNN_DAEMON_SOCK=" + filepath.Join(stateDir, "daemon.sock"),
		"TUNN_DATA=" + filepath.Join(m.scratchDir, "data"),
		"TUNN_RUNTIME=" + filepath.Join(m.scratchDir, "rt"),
		"TUNN_STUN=" + stunEnv,
		"TUNN_STUN_SECONDARY=off",
		"TUNN_SYNC=false",
		"TUNN_DEBUG=1",
	}
	if m.udpProxy != nil {
		overrides = append(overrides, "TUNN_DIRECT_ADVERTISE="+m.directPrefix+m.udpProxy.ListenAddr())
	}
	overrides = append(overrides, extraEnv...)
	overrides = append(overrides, m.extraEnv...)
	return mergeEnv(stripEnvPrefixes(baseEnv, stripPrefixes...), overrides)
}

func (m *managedNode) daemonSockPath() string {
	stateDir := m.nodeState
	if stateDir == "" {
		stateDir = filepath.Join(m.scratchDir, "state")
	}
	return filepath.Join(stateDir, "daemon.sock")
}

func (m *managedNode) appConfigPath() string {
	return filepath.Join(m.scratchDir, "cfg", "ext", "app.json")
}

func (m *managedNode) writeAppConfig(shellCmd string) error {
	cfgPath := m.appConfigPath()
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		return fmt.Errorf("mkdir ext config dir %s: %w", m.name, err)
	}
	raw, err := json.Marshal(struct {
		Shell string `json:"shell,omitempty"`
	}{Shell: shellCmd})
	if err != nil {
		return err
	}
	if err := os.WriteFile(cfgPath, append(raw, '\n'), 0o600); err != nil {
		return fmt.Errorf("write app.json %s: %w", m.name, err)
	}
	return nil
}

func (m *managedNode) startLocked() error {
	// Remove stale daemon.json before starting so waitNodeDirectPort observes
	// the newly bound port rather than a previous incarnation's port.
	_ = os.Remove(filepath.Join(m.nodeState, "daemon.json"))

	p := prefs.Default()
	p.Relay = m.relayAddr
	p.Node.Enabled = true
	p.Node.PeerRelay = m.peerRelay
	if m.tunnAppBin != "" {
		// Muxer configuration lives in $TUNN_CONFIG/ext/app.json for tunn-app;
		// keep prefs.Node.Shell empty for bare-shell fallback.
		p.Node.Shell = ""
		if err := m.writeAppConfig(m.shellCmd); err != nil {
			return err
		}
	} else {
		p.Node.Shell = m.shellCmd
	}
	if err := prefs.Save(filepath.Join(m.scratchDir, "data"), p); err != nil {
		return fmt.Errorf("save node prefs %s: %w", m.name, err)
	}

	args := []string{"_daemon", "--no-panel"}

	cmd := exec.Command(m.tunnBin, args...)
	cmd.Env = m.env(os.Environ())
	cmd.Stdout = m.logFile
	cmd.Stderr = m.logFile

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start tunn node %s: %w", m.name, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	m.cmd = cmd
	m.done = done
	m.stopped = false
	m.exitDesc = ""

	hostKey, err := waitNodeOnline(m.relay.Current(), m.roomID, m.name, 20*time.Second)
	if err != nil {
		return err
	}
	m.hostKey = hostKey
	if m.udpProxy != nil {
		directPort, err := waitNodeDirectPort(filepath.Join(m.nodeState, "daemon.json"), 5*time.Second)
		if err != nil {
			return err
		}
		if err := m.udpProxy.SetUpstream(fmt.Sprintf("127.0.0.1:%d", directPort)); err != nil {
			return fmt.Errorf("udpProxy.SetUpstream (%s): %w", m.name, err)
		}
	}
	if m.tunnAppBin != "" {
		if err := m.startTunnAppLocked(); err != nil {
			return err
		}
	}
	return nil
}

func (m *managedNode) startTunnAppLocked() error {
	if m.tunnAppBin == "" {
		return fmt.Errorf("tunn-app binary not configured for %s", m.name)
	}
	if !m.tunnAppStopped && m.tunnAppCmd != nil && m.tunnAppCmd.Process != nil {
		select {
		case <-m.tunnAppDone:
			m.tunnAppStopped = true
		default:
			return nil
		}
	}
	sockPath := m.daemonSockPath()
	if err := waitUnixStatus(sockPath, 10*time.Second, nil); err != nil {
		return fmt.Errorf("wait daemon.sock %s: %w", m.name, err)
	}
	cmd := exec.Command(m.tunnAppBin, "--socket", sockPath)
	cmd.Env = m.env(os.Environ())
	logOut := m.tunnAppLogFile
	if logOut == nil {
		logOut = m.logFile
	}
	cmd.Stdout = logOut
	cmd.Stderr = logOut
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start tunn-app %s: %w", m.name, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	m.tunnAppCmd = cmd
	m.tunnAppDone = done
	m.tunnAppStopped = false

	err := waitUnixStatus(sockPath, 10*time.Second, func(st *daemonStatusSnapshot) (bool, error) {
		select {
		case exitErr := <-done:
			m.tunnAppStopped = true
			return false, fmt.Errorf("tunn-app exited early (%v)", exitErr)
		default:
		}
		if st == nil {
			return false, nil
		}
		entry, ok := st.Extensions["app"]
		return ok && entry.Transport == ext.TransportYamux, nil
	})
	if err != nil {
		m.stopTunnAppLocked()
		return fmt.Errorf("wait tunn-app registration %s: %w", m.name, err)
	}
	return nil
}

func (m *managedNode) stopTunnAppLocked() {
	if m.tunnAppStopped || m.tunnAppCmd == nil || m.tunnAppCmd.Process == nil {
		return
	}
	m.tunnAppStopped = true
	select {
	case <-m.tunnAppDone:
	default:
		_ = m.tunnAppCmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-m.tunnAppDone:
		case <-time.After(3 * time.Second):
			_ = m.tunnAppCmd.Process.Kill()
			<-m.tunnAppDone
		}
	}
}

func (m *managedNode) StopTunnApp() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopTunnAppLocked()
	sockPath := m.daemonSockPath()
	return waitUnixStatus(sockPath, 5*time.Second, func(st *daemonStatusSnapshot) (bool, error) {
		if st == nil {
			return false, nil
		}
		_, exists := st.Extensions["app"]
		return !exists, nil
	})
}

func (m *managedNode) StartTunnApp() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.startTunnAppLocked()
}

func (m *managedNode) DaemonStatus() (*daemonStatusSnapshot, error) {
	return fetchUnixStatus(m.daemonSockPath())
}

type daemonStatusSnapshot struct {
	Stats *struct {
		CPU  int `json:"cpu"`
		Mem  int `json:"mem"`
		Disk int `json:"disk"`
	} `json:"stats,omitempty"`
	Extensions map[string]ext.StatusEntry `json:"extensions,omitempty"`
}

func fetchUnixStatus(sockPath string) (*daemonStatusSnapshot, error) {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 2 * time.Second}
	resp, err := client.Get("http://daemon/v1/status")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET /v1/status HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var snap daemonStatusSnapshot
	if err := json.Unmarshal(body, &snap); err != nil {
		return nil, err
	}
	return &snap, nil
}

func waitUnixStatus(sockPath string, timeout time.Duration, pred func(*daemonStatusSnapshot) (bool, error)) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		snap, err := fetchUnixStatus(sockPath)
		if err == nil {
			if pred == nil {
				return nil
			}
			ok, fatalErr := pred(snap)
			if fatalErr != nil {
				return fatalErr
			}
			if ok {
				return nil
			}
		} else {
			lastErr = err
		}
		time.Sleep(50 * time.Millisecond)
	}
	if lastErr != nil {
		return fmt.Errorf("timeout waiting for %s: %w", sockPath, lastErr)
	}
	return fmt.Errorf("timeout waiting for condition on %s", sockPath)
}

func (m *managedNode) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()
}

func (m *managedNode) stopLocked() {
	m.stopTunnAppLocked()
	if m.stopped || m.cmd == nil || m.cmd.Process == nil {
		return
	}
	m.stopped = true
	var waitErr error
	select {
	case waitErr = <-m.done:
	default:
		_ = m.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case waitErr = <-m.done:
		case <-time.After(3 * time.Second):
			_ = m.cmd.Process.Kill()
			waitErr = <-m.done
		}
	}
	m.exitDesc = formatProcessExit(m.cmd.ProcessState, waitErr)
}

func (m *managedNode) Restart() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()
	// Wait briefly for relay to mark the previous tunnel down before re-registering.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		online := false
		if srv := m.relay.Current(); srv != nil {
			for _, n := range srv.Mesh.Online(m.roomID) {
				if n.Name == m.name {
					online = true
					break
				}
			}
		}
		if !online {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return m.startLocked()
}

func (m *managedNode) CloseLog() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tunnAppLogFile != nil {
		_ = m.tunnAppLogFile.Sync()
		_ = m.tunnAppLogFile.Close()
		m.tunnAppLogFile = nil
	}
	if m.logFile != nil {
		_ = m.logFile.Sync()
		_ = m.logFile.Close()
		m.logFile = nil
	}
}

func (m *managedNode) SnapshotBeforeTeardown() (pid int, alive bool, fdCount int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cmd == nil || m.cmd.Process == nil {
		return 0, false, -1
	}
	pid = m.cmd.Process.Pid
	alive = true
	select {
	case err := <-m.done:
		alive = false
		m.stopped = true
		m.exitDesc = formatProcessExit(m.cmd.ProcessState, err)
	default:
	}
	fdCount = -1
	if alive {
		fdCount = openFDCount(pid)
	}
	return pid, alive, fdCount
}

func (m *managedNode) ExitDesc() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.exitDesc
}

func (m *managedNode) HostKey() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hostKey
}

// auxController manages on-demand auxiliary nodes (WAN srflx node, peer-relay
// helper node) and primary-node restart/fault control endpoints mounted onto
// the primary NetFaultProxy's HTTP control server.
type auxController struct {
	mu         sync.Mutex
	primary    *managedNode
	nodeProxy  *NetFaultProxy
	tunnBin    string
	tunnAppBin string
	relayAddr  string
	relay      *relayServer
	roomID     string
	scratchDir string
	outDir     string
	mux        *isolatedMuxer
	logFn      func(netfaultEvent)

	wanNode            *managedNode
	wanUDPProxy        *UDPFaultProxy
	peerNode           *managedNode
	peerUDPProxy       *UDPFaultProxy
	shortGraceNode     *managedNode
	shortGraceUDPProxy *UDPFaultProxy
	bareNode           *managedNode
}

func (a *auxController) Close() {
	a.mu.Lock()
	wan := a.wanNode
	wanUDP := a.wanUDPProxy
	peer := a.peerNode
	peerUDP := a.peerUDPProxy
	shortGrace := a.shortGraceNode
	shortGraceUDP := a.shortGraceUDPProxy
	bare := a.bareNode
	a.mu.Unlock()

	if wan != nil {
		wan.Stop()
		wan.CloseLog()
	}
	if wanUDP != nil {
		_ = wanUDP.Close()
	}
	if peer != nil {
		peer.Stop()
		peer.CloseLog()
	}
	if peerUDP != nil {
		_ = peerUDP.Close()
	}
	if shortGrace != nil {
		shortGrace.Stop()
		shortGrace.CloseLog()
	}
	if shortGraceUDP != nil {
		_ = shortGraceUDP.Close()
	}
	if bare != nil {
		bare.Stop()
		bare.CloseLog()
	}
}

func (a *auxController) Register(mux *http.ServeMux) {
	mux.HandleFunc("/node/status", a.handleNodeStatus)
	mux.HandleFunc("/node/profile", a.handleNodeProfile)
	mux.HandleFunc("/node/drop", a.handleNodeDrop)
	mux.HandleFunc("/node/restart", a.handleNodeRestart)
	mux.HandleFunc("/nodes/host_keys", a.handleNodesHostKeys)
	mux.HandleFunc("/relay/restart", a.handleRelayRestart)
	mux.HandleFunc("/wan_node/start", a.handleWANNodeStart)
	mux.HandleFunc("/wan_udp/status", udpControl(a.wanUDP, "wan node not started", (*UDPFaultProxy).handleStatus))
	mux.HandleFunc("/wan_udp/blackhole", udpControl(a.wanUDP, "wan node not started", (*UDPFaultProxy).handleBlackhole))
	mux.HandleFunc("/wan_udp/clean", udpControl(a.wanUDP, "wan node not started", (*UDPFaultProxy).handleClean))
	mux.HandleFunc("/wan_udp/impair", udpControl(a.wanUDP, "wan node not started", (*UDPFaultProxy).handleImpair))
	mux.HandleFunc("/wan_udp/rebind_upstream", udpControl(a.wanUDP, "wan node not started", (*UDPFaultProxy).handleRebindUpstream))
	mux.HandleFunc("/peer_relay/start", a.handlePeerRelayStart)
	mux.HandleFunc("/peer_relay/stop", a.handlePeerRelayStop)
	mux.HandleFunc("/short_grace_node/start", a.handleShortGraceNodeStart)
	mux.HandleFunc("/short_grace_node/status", a.handleShortGraceNodeStatus)
	mux.HandleFunc("/short_grace_udp/status", udpControl(a.shortGraceUDP, "short grace node not started", (*UDPFaultProxy).handleStatus))
	mux.HandleFunc("/short_grace_udp/blackhole", udpControl(a.shortGraceUDP, "short grace node not started", (*UDPFaultProxy).handleBlackhole))
	mux.HandleFunc("/short_grace_udp/clean", udpControl(a.shortGraceUDP, "short grace node not started", (*UDPFaultProxy).handleClean))
	mux.HandleFunc("/short_grace_udp/impair", udpControl(a.shortGraceUDP, "short grace node not started", (*UDPFaultProxy).handleImpair))
	mux.HandleFunc("/tunn_app/stop", a.handleTunnAppStop)
	mux.HandleFunc("/tunn_app/start", a.handleTunnAppStart)
	mux.HandleFunc("/bare_node/start", a.handleBareNodeStart)
}

func (a *auxController) handleNodeStatus(w http.ResponseWriter, r *http.Request) {
	a.nodeProxy.handleStatus(w, r)
}

func (a *auxController) handleNodeProfile(w http.ResponseWriter, r *http.Request) {
	a.nodeProxy.handleProfile(w, r)
}

func (a *auxController) handleNodeDrop(w http.ResponseWriter, r *http.Request) {
	a.nodeProxy.handleDrop(w, r)
}

func (a *auxController) handleNodeRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	if err := a.primary.Restart(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"restarted":     true,
		"node_name":     a.primary.name,
		"node_host_key": a.primary.HostKey(),
	})
}

func (a *auxController) handleNodesHostKeys(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET required", http.StatusMethodNotAllowed)
		return
	}
	keys := make(map[string]string)
	if a.primary != nil {
		if hk := a.primary.HostKey(); hk != "" {
			keys[a.primary.name] = hk
		}
	}
	a.mu.Lock()
	auxNodes := []*managedNode{a.wanNode, a.peerNode, a.shortGraceNode, a.bareNode}
	a.mu.Unlock()
	for _, n := range auxNodes {
		if n != nil {
			if hk := n.HostKey(); hk != "" {
				keys[n.name] = hk
			}
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(keys)
}

func (a *auxController) handleRelayRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	if a.relay == nil {
		http.Error(w, "relay server not configured", http.StatusServiceUnavailable)
		return
	}
	if a.logFn != nil {
		a.logFn(netfaultEvent{Event: "relay_restart_start"})
	}
	if err := a.relay.Restart(a.roomID, a.primary.name, 20*time.Second); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if a.logFn != nil {
		a.logFn(netfaultEvent{Event: "relay_restart_done", Note: "node=" + a.primary.name})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"restarted": true,
		"node_name": a.primary.name,
	})
}

func (a *auxController) handleWANNodeStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	a.mu.Lock()
	if a.wanNode == nil {
		udpProxy, err := StartUDPFaultProxy("", a.logFn)
		if err != nil {
			a.mu.Unlock()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		mn, err := newManagedNode(managedNodeConfig{
			Name:           "qa-node-wan",
			TunnBin:        a.tunnBin,
			TunnAppBin:     a.tunnAppBin,
			RelayAddr:      a.relayAddr,
			ShellCmd:       a.mux.ShellCmd,
			PeerRelay:      true,
			DirectPrefix:   "srflx:",
			UDPProxy:       udpProxy,
			Relay:          a.relay,
			RoomID:         a.roomID,
			ScratchDir:     a.scratchDir,
			LogPath:        filepath.Join(a.outDir, "node-wan.log"),
			TunnAppLogPath: filepath.Join(a.outDir, "tunn-app-wan.log"),
			Mux:            a.mux,
		})
		if err != nil {
			_ = udpProxy.Close()
			a.mu.Unlock()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := mn.Start(); err != nil {
			mn.Stop()
			mn.CloseLog()
			_ = udpProxy.Close()
			a.mu.Unlock()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		a.wanNode = mn
		a.wanUDPProxy = udpProxy
	}
	nodeName := a.wanNode.name
	nodeHostKey := a.wanNode.HostKey()
	udpAddr := a.wanUDPProxy.ListenAddr()
	a.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"node_name":      nodeName,
		"node_host_key":  nodeHostKey,
		"udp_proxy_addr": udpAddr,
	})
}

func (a *auxController) wanUDP() *UDPFaultProxy {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.wanUDPProxy
}

func (a *auxController) handlePeerRelayStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	a.mu.Lock()
	if a.peerNode == nil {
		// Bind qa-peer-relay's UDP proxy on a real non-loopback LAN IPv4
		// address (when available) and advertise it as a host candidate so the
		// relay server's cleanCandidates keeps it (loopback is stripped).
		bindIP := net.IPv4(127, 0, 0, 1)
		for _, a := range netiface.List() {
			if a.IP.Is4() {
				bindIP = net.IP(a.IP.AsSlice())
				break
			}
		}
		udpProxy, err := StartUDPFaultProxyOn(bindIP, "", a.logFn)
		if err != nil {
			a.mu.Unlock()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		mn, err := newManagedNode(managedNodeConfig{
			Name:         "qa-peer-relay",
			TunnBin:      a.tunnBin,
			RelayAddr:    a.relayAddr,
			ShellCmd:     "",
			PeerRelay:    true,
			DirectPrefix: "host:",
			UDPProxy:     udpProxy,
			Relay:        a.relay,
			RoomID:       a.roomID,
			ScratchDir:   a.scratchDir,
			LogPath:      filepath.Join(a.outDir, "node-peer-relay.log"),
		})
		if err != nil {
			_ = udpProxy.Close()
			a.mu.Unlock()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := mn.Start(); err != nil {
			mn.Stop()
			mn.CloseLog()
			_ = udpProxy.Close()
			a.mu.Unlock()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		a.peerNode = mn
		a.peerUDPProxy = udpProxy
	}
	nodeName := a.peerNode.name
	nodeHostKey := a.peerNode.HostKey()
	udpAddr := a.peerUDPProxy.ListenAddr()
	a.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"node_name":      nodeName,
		"node_host_key":  nodeHostKey,
		"udp_proxy_addr": udpAddr,
	})
}

func (a *auxController) handlePeerRelayStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	a.mu.Lock()
	peer := a.peerNode
	peerUDP := a.peerUDPProxy
	a.peerNode = nil
	a.peerUDPProxy = nil
	a.mu.Unlock()

	if peer != nil {
		peer.Stop()
		peer.CloseLog()
	}
	if peerUDP != nil {
		_ = peerUDP.Close()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"stopped": peer != nil})
}

func (a *auxController) handleShortGraceNodeStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	graceTTL := 2000 * time.Millisecond
	if r.Body != nil {
		var req struct {
			GraceTTLMs int `json:"grace_ttl_ms"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil && req.GraceTTLMs > 0 {
			graceTTL = time.Duration(req.GraceTTLMs) * time.Millisecond
		}
	}

	a.mu.Lock()
	if a.shortGraceNode == nil {
		udpProxy, err := StartUDPFaultProxy("", a.logFn)
		if err != nil {
			a.mu.Unlock()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		mn, err := newManagedNode(managedNodeConfig{
			Name:           "qa-node-short-grace",
			TunnBin:        a.tunnBin,
			TunnAppBin:     a.tunnAppBin,
			RelayAddr:      a.relayAddr,
			ShellCmd:       a.mux.ShellCmd,
			PeerRelay:      false,
			UDPProxy:       udpProxy,
			Relay:          a.relay,
			RoomID:         a.roomID,
			ScratchDir:     a.scratchDir,
			LogPath:        filepath.Join(a.outDir, "node-short-grace.log"),
			TunnAppLogPath: filepath.Join(a.outDir, "tunn-app-short-grace.log"),
			Mux:            a.mux,
			ExtraEnv:       []string{"TUNN_RESUME_GRACE_TTL=" + graceTTL.String()},
		})
		if err != nil {
			_ = udpProxy.Close()
			a.mu.Unlock()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := mn.Start(); err != nil {
			mn.Stop()
			mn.CloseLog()
			_ = udpProxy.Close()
			a.mu.Unlock()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		a.shortGraceNode = mn
		a.shortGraceUDPProxy = udpProxy
	}
	node := a.shortGraceNode
	nodeName := node.name
	udpAddr := a.shortGraceUDPProxy.ListenAddr()
	a.mu.Unlock()

	pid, _, _ := node.SnapshotBeforeTeardown()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"node_name":      nodeName,
		"node_host_key":  node.HostKey(),
		"udp_proxy_addr": udpAddr,
		"pid":            pid,
	})
}

func (a *auxController) handleShortGraceNodeStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET required", http.StatusMethodNotAllowed)
		return
	}
	a.mu.Lock()
	node := a.shortGraceNode
	a.mu.Unlock()

	started := node != nil
	alive := false
	pid := 0
	if node != nil {
		pid, alive, _ = node.SnapshotBeforeTeardown()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"started": started,
		"alive":   alive,
		"pid":     pid,
	})
}

func (a *auxController) shortGraceUDP() *UDPFaultProxy {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.shortGraceUDPProxy
}

func (a *auxController) handleTunnAppStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	if err := a.primary.StopTunnApp(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	st, _ := a.primary.DaemonStatus()
	w.Header().Set("Content-Type", "application/json")
	var exts map[string]ext.StatusEntry
	if st != nil {
		exts = st.Extensions
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":         true,
		"extensions": exts,
	})
}

func (a *auxController) handleTunnAppStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	if err := a.primary.StartTunnApp(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	st, _ := a.primary.DaemonStatus()
	w.Header().Set("Content-Type", "application/json")
	var exts map[string]ext.StatusEntry
	if st != nil {
		exts = st.Extensions
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":         true,
		"extensions": exts,
	})
}

func (a *auxController) handleBareNodeStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	a.mu.Lock()
	if a.bareNode == nil {
		mn, err := newManagedNode(managedNodeConfig{
			Name:       "qa-bare",
			TunnBin:    a.tunnBin,
			RelayAddr:  a.relayAddr,
			ShellCmd:   "",
			PeerRelay:  false,
			Relay:      a.relay,
			RoomID:     a.roomID,
			ScratchDir: a.scratchDir,
			LogPath:    filepath.Join(a.outDir, "node-bare.log"),
		})
		if err != nil {
			a.mu.Unlock()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := mn.Start(); err != nil {
			mn.Stop()
			mn.CloseLog()
			a.mu.Unlock()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		a.bareNode = mn
	}
	nodeName := a.bareNode.name
	nodeHostKey := a.bareNode.HostKey()
	a.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"node_name":     nodeName,
		"node_host_key": nodeHostKey,
	})
}
