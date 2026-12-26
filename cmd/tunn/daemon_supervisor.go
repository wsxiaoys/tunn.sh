package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/webproxy"
	"tunn.sh/internal/x/link/listener"
)

type unixSocketCtxKey struct{}

func withUnixSocketContext(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), unixSocketCtxKey{}, true)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func isUnixSocketRequest(ctx context.Context) bool {
	v, _ := ctx.Value(unixSocketCtxKey{}).(bool)
	return v
}

const (
	windowsSystemDeviceErr = "device/PAC cannot be enabled under a Windows --system (S4U) service; re-run `tunn connect --session` or install as a non-elevated logon task"
	noPanelDeviceErr       = "device/PAC cannot be enabled when the daemon is running with --no-panel"
	panelUnavailableErr    = "device/PAC cannot be enabled because the panel port was unavailable at daemon startup; restart the daemon with an available --port"
)

// nodeStopTimeout bounds how long stopNodeLocked waits for the cancelled Node
// goroutine to exit before proceeding. Var so unit tests can shrink it.
var nodeStopTimeout = 5 * time.Second

// daemonSupervisorConfig configures the unified `tunn _daemon` supervisor.
type daemonSupervisorConfig struct {
	RelayOverride      string
	RelaySet           bool
	ShellOverride      string
	ShellSet           bool
	PeerRelayOverride  bool
	PeerRelaySet       bool
	MDNSOverride       bool
	MDNSSet            bool
	DirectPortOverride int
	DirectPortSet      bool
	PanelPortOverride  int
	PanelPortSet       bool
	NoPanel            bool
	LogPath            string
	ExtraLog           io.Writer
	OnReady            func(panelAddr, sockPath string)
	OnShutdown         func()
}

type daemonSupervisor struct {
	cfg        daemonSupervisorConfig
	ctx        context.Context
	cancel     context.CancelFunc
	shutdownCh chan struct{}
	stderr     io.Writer
	logPath    string

	ring      *logRing
	nodeLog   io.Writer
	deviceLog io.Writer
	panelLog  io.Writer

	panelAddr string
	panelPort int
	sockPath  string

	// Diagnostic ping handler (available even when Device is stopped).
	pingRT *upRuntime

	// Serializes prefs.json read-modify-write operations across LocalAPI handlers.
	prefsMu sync.Mutex

	// Node subsystem state.
	nodeOpMu     sync.Mutex
	nodeMu       sync.Mutex
	nodeRunning  bool
	nodeCancel   context.CancelFunc
	nodeDone     chan struct{}
	signalOpener *node.SignalOpener
	sigGrace     *resumeGraceSignal

	// Device subsystem state.
	devMu             sync.Mutex
	devRunning        bool
	devRT             *upRuntime
	devExitSrv        *exit.MixedServer
	devExitClient     *exit.Client
	devProxy          *webproxy.Handler
	devRestoreExclude func()
	devExitErrDone    chan struct{}

	// Built-in SignalMux state.
	sigOpMu     sync.Mutex
	sigMu       sync.Mutex
	sigClosed   bool
	sigRunning  bool
	sigAllowSSH bool
	sigCancel   context.CancelFunc
	sigDone     chan struct{}

	// Unified room info cache from `ssh <relay> info --json` (shared with
	// upRuntime so status roles and exit/topology peers ride one poll).
	roomCache *roomInfoCache

	// Short-TTL cache for the local node name used by localSecurityMiddleware
	// so incoming <self>.tunn requests do not re-read daemon.json on every hit.
	selfNodeMu    sync.Mutex
	selfNodeCache string
	selfNodeAt    time.Time

	// Fatal/exit propagation when Node exits on its own with Device stopped.
	exitCodeMu sync.Mutex
	exitCode   int
	hasExit    bool
}

func isWindowsSystemDaemon() bool {
	return (upGOOS == "windows" || connectGOOS == "windows") && node.IsSystemTask(env.StateDir())
}

// runUnifiedDaemon runs the unified `tunn _daemon` supervisor hosting:
//   - Control Plane ($TUNN_STATE/daemon.sock + optional 127.0.0.1:<panel_port>)
//   - Unified rotating $TUNN_STATE/daemon.log + tagged logRing
//   - Node subsystem (independent context for hot start/stop/reload)
//   - Device subsystem (independent context for hot start/stop without disturbing Node)
//   - Built-in SignalMux (prefers Node yamux uplink; falls back to SSH when Device enabled)
func runUnifiedDaemon(parentCtx context.Context, cfg daemonSupervisorConfig, stderr io.Writer) int {
	if stderr == nil {
		stderr = io.Discard
	}
	stateDir := env.StateDir()
	lock, err := node.LockDaemon(stateDir)
	if err != nil {
		fmt.Fprintln(stderr, err)
		var running *node.DaemonRunningError
		if errors.As(err, &running) {
			return 0
		}
		return exitErr
	}
	defer lock.Release()

	watchCtx, stopEventWatch := node.WatchStopEvent(parentCtx, stateDir)
	defer stopEventWatch()

	ctx, cancel := context.WithCancel(watchCtx)
	defer cancel()

	logPath := cfg.LogPath
	if logPath == "" {
		logPath = daemonLogFilePath()
	}

	ring := newLogRing(upLogRingCap)
	var fileWriters []io.Writer
	var logFile io.Closer
	if logPath != "" {
		if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
			fmt.Fprintf(stderr, "tunn.sh: _daemon: cannot create log directory: %v\n", err)
			return exitErr
		}
		rl, err := node.OpenRotatingLog(logPath, node.DefaultMaxLogBytes)
		if err != nil {
			fmt.Fprintf(stderr, "tunn.sh: _daemon: cannot open log file: %v\n", err)
			return exitErr
		}
		logFile = rl
		fileWriters = append(fileWriters, rl)
	}
	if cfg.ExtraLog != nil {
		fileWriters = append(fileWriters, cfg.ExtraLog)
	}
	var fileOut io.Writer
	if len(fileWriters) > 0 {
		fileOut = &syncWriter{w: io.MultiWriter(fileWriters...)}
	}
	defer func() {
		if logFile != nil {
			_ = logFile.Close()
		}
	}()

	d := &daemonSupervisor{
		cfg:          cfg,
		ctx:          ctx,
		cancel:       cancel,
		shutdownCh:   make(chan struct{}),
		stderr:       stderr,
		logPath:      logPath,
		ring:         ring,
		nodeLog:      ring.TaggedWriter(logSourceNode, fileOut),
		deviceLog:    ring.TaggedWriter(logSourceDevice, fileOut),
		panelLog:     ring.TaggedWriter(logSourcePanel, fileOut),
		sockPath:     daemonSockPath(),
		signalOpener: node.NewSignalOpener(),
		sigGrace:     newResumeGraceSignal(stderr),
	}
	defer d.sigGrace.Stop()

	d.roomCache = newRoomInfoCache(d.shutdownCh, d.effectiveRelay)

	d.pingRT = &upRuntime{
		relay:        d.effectiveRelay(),
		ring:         ring,
		logw:         d.panelLog,
		pingResults:  make(map[string]ping.PingResult),
		pingInFlight: make(map[string]*pingCall),
		shutdownCh:   d.shutdownCh,
	}

	d.signalOpener.SetOnChange(func(bool) {
		d.syncSignalMux()
	})

	// Bind Unix control socket ($TUNN_STATE/daemon.sock, mode 0600).
	if err := os.MkdirAll(filepath.Dir(d.sockPath), 0o755); err != nil {
		fmt.Fprintf(stderr, "tunn.sh: _daemon: socket dir: %v\n", err)
		return exitErr
	}
	_ = os.Remove(d.sockPath)
	unixLn, err := net.Listen("unix", d.sockPath)
	if err != nil {
		fmt.Fprintf(stderr, "tunn.sh: _daemon: listen %s: %v\n", d.sockPath, err)
		return exitErr
	}
	if err := os.Chmod(d.sockPath, 0o600); err != nil {
		_ = unixLn.Close()
		_ = os.Remove(d.sockPath)
		fmt.Fprintf(stderr, "tunn.sh: _daemon: chmod %s: %v\n", d.sockPath, err)
		return exitErr
	}
	defer func() {
		_ = os.Remove(d.sockPath)
	}()

	var legacyMigrated bool
	if !cfg.NoPanel {
		legacyMigrated = cleanupLegacyUpService(d.panelLog)
	}

	// Determine initial subsystems from prefs.json before binding the optional
	// TCP panel listener so pure-Node daemons can fall back to daemon.sock-only
	// when the default panel port is already in use by another user/process.
	// If neither Node nor Device is explicitly enabled (e.g. direct
	// `tunn _daemon --relay ...` invocation or an upgraded pre-Phase-2 unit
	// without prefs.node.enabled), default to Node.
	p, _ := prefs.Load(env.DataDir())
	wantNode := p.Node.Enabled
	wantDevice := p.Device.Enabled
	if !wantNode && !wantDevice {
		wantNode = true
	}

	// Optionally bind TCP panel listener (127.0.0.1:<panel_port>).
	var tcpLn net.Listener
	if !cfg.NoPanel {
		wantPort := d.effectivePanelPort()
		listenAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(wantPort))
		tcpLn, err = net.Listen("tcp", listenAddr)
		if err != nil && legacyMigrated {
			// Legacy launchctl bootout / schtasks /End can return before the old
			// tunn-up process finishes exiting and releases the panel port.
			deadline := time.Now().Add(2500 * time.Millisecond)
			for err != nil && time.Now().Before(deadline) && ctx.Err() == nil {
				time.Sleep(75 * time.Millisecond)
				tcpLn, err = net.Listen("tcp", listenAddr)
			}
		}
		if err != nil {
			if !wantDevice && !cfg.PanelPortSet {
				fmt.Fprintf(stderr, "tunn.sh: _daemon: warning: panel listen %s failed (%v); continuing without TCP panel (daemon.sock remains active)\n", listenAddr, err)
				fmt.Fprintf(d.panelLog, "warning: panel listen %s failed (%v); continuing without TCP panel (daemon.sock remains active)\n", listenAddr, err)
				tcpLn = nil
				d.panelAddr = ""
				d.panelPort = 0
			} else {
				_ = unixLn.Close()
				fmt.Fprintf(stderr, "tunn.sh: _daemon: listen %s: %v\n", listenAddr, err)
				fmt.Fprintf(d.panelLog, "listen %s: %v\n", listenAddr, err)
				return exitErr
			}
		} else {
			d.panelAddr = tcpLn.Addr().String()
			d.panelPort = tcpLn.Addr().(*net.TCPAddr).Port
		}
	}

	mux := d.buildMux()

	unixSrv := &http.Server{
		Handler:           withUnixSocketContext(mux),
		ReadHeaderTimeout: 30 * time.Second,
		ErrorLog:          log.New(d.panelLog, "", 0),
	}
	if cfg.OnShutdown != nil {
		unixSrv.RegisterOnShutdown(cfg.OnShutdown)
	}

	var tcpSrv *http.Server
	if tcpLn != nil {
		secured := localSecurityMiddleware(d.panelPort, mux, d.selfNodeName)
		panelHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect && !r.URL.IsAbs() && r.URL.Host == "" && r.URL.Path == webproxy.PACPath {
				if ph := d.activeProxyHandler(); ph != nil {
					ph.ServeHTTP(w, r)
					return
				}
				writeJSONError(w, http.StatusServiceUnavailable, "device subsystem is stopped")
				return
			}
			secured.ServeHTTP(w, r)
		})
		tcpSrv = &http.Server{
			Handler:           panelHandler,
			ReadHeaderTimeout: 30 * time.Second,
			ErrorLog:          log.New(d.panelLog, "", 0),
		}
	}

	srvErr := make(chan error, 2)
	go func() {
		if err := unixSrv.Serve(unixLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			srvErr <- err
		}
	}()
	if tcpSrv != nil && tcpLn != nil {
		go func() {
			if err := tcpSrv.Serve(tcpLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				srvErr <- err
			}
		}()
	}

	if wantDevice {
		if err := d.startDevice(); err != nil {
			fmt.Fprintf(d.deviceLog, "startup device failed: %v\n", err)
			fmt.Fprintf(stderr, "tunn.sh: _daemon: device: %v\n", err)
			if !wantNode {
				d.shutdown(unixSrv, tcpSrv)
				return exitErr
			}
		}
	}
	if wantNode {
		d.startNode(true)
	}

	d.refreshRoomRolesAsync()

	fmt.Fprintf(d.panelLog, "daemon ready (sock=%s, panel=%s, node=%v, device=%v, relay=%s)\n",
		d.sockPath, d.panelAddr, wantNode, d.isDeviceRunning(), d.effectiveRelay())

	if cfg.OnReady != nil {
		cfg.OnReady(d.panelAddr, d.sockPath)
	}

	var exitCode int
	select {
	case <-ctx.Done():
		d.exitCodeMu.Lock()
		if d.hasExit {
			exitCode = d.exitCode
		}
		d.exitCodeMu.Unlock()
	case err := <-srvErr:
		if err != nil {
			fmt.Fprintf(stderr, "tunn.sh: _daemon: http: %v\n", err)
			fmt.Fprintf(d.panelLog, "http server error: %v\n", err)
			exitCode = exitErr
		}
	}

	d.shutdown(unixSrv, tcpSrv)
	return exitCode
}

func (d *daemonSupervisor) shutdown(unixSrv, tcpSrv *http.Server) {
	d.cancel()
	close(d.shutdownCh)

	// Stop SignalMux first so callers fail fast.
	d.stopSignalMux()

	// Stop Node subsystem cleanly.
	d.stopNode()

	// Stop Device subsystem cleanly. On service exit (SIGTERM/SIGINT), do NOT
	// restore PAC so prefs.Web.Enabled=true re-applies on restart/upgrade.
	// Explicit `POST /v1/device/stop` (`tunn down`) already restored PAC.
	_, _, _ = d.stopDevice(false)

	shutCtx, shutCancel := context.WithTimeout(context.Background(), upShutdownWait)
	defer shutCancel()
	if tcpSrv != nil {
		if err := tcpSrv.Shutdown(shutCtx); err != nil {
			_ = tcpSrv.Close()
		}
	}
	if unixSrv != nil {
		if err := unixSrv.Shutdown(shutCtx); err != nil {
			_ = unixSrv.Close()
		}
	}
}

func (d *daemonSupervisor) effectiveRelay() string {
	p, _ := prefs.Load(env.DataDir())
	if d.cfg.RelaySet && strings.TrimSpace(d.cfg.RelayOverride) != "" {
		return strings.TrimSpace(d.cfg.RelayOverride)
	}
	if strings.TrimSpace(p.Relay) != "" {
		return p.EffectiveRelay()
	}
	if strings.TrimSpace(d.cfg.RelayOverride) != "" {
		return strings.TrimSpace(d.cfg.RelayOverride)
	}
	return prefs.DefaultRelay
}

func (d *daemonSupervisor) effectivePanelPort() int {
	if d.cfg.PanelPortSet && d.cfg.PanelPortOverride >= 1 && d.cfg.PanelPortOverride <= 65534 {
		return d.cfg.PanelPortOverride
	}
	p, _ := prefs.Load(env.DataDir())
	if p.PanelPort >= 1 && p.PanelPort <= 65534 {
		return p.PanelPort
	}
	if upDefaultPort >= 1 && upDefaultPort <= 65534 {
		return upDefaultPort
	}
	return prefs.DefaultPanelPort
}

func (d *daemonSupervisor) buildNodeConfig(applyOverrides bool) node.Config {
	p, _ := prefs.Load(env.DataDir())
	relay := p.EffectiveRelay()
	shell := p.Node.Shell
	noRelay := !p.Node.PeerRelay
	noMDNS := !p.Node.MDNS
	directPort := p.Node.DirectPort

	if applyOverrides {
		if d.cfg.RelaySet || (strings.TrimSpace(p.Relay) == "" && strings.TrimSpace(d.cfg.RelayOverride) != "") {
			relay = d.cfg.RelayOverride
		}
		if d.cfg.ShellSet || (shell == "" && d.cfg.ShellOverride != "") {
			shell = d.cfg.ShellOverride
		}
		if d.cfg.PeerRelaySet {
			noRelay = !d.cfg.PeerRelayOverride
		}
		if d.cfg.MDNSSet {
			noMDNS = !d.cfg.MDNSOverride
		}
		if d.cfg.DirectPortSet || (directPort == 0 && d.cfg.DirectPortOverride > 0) {
			directPort = d.cfg.DirectPortOverride
		}
	}

	cfg := nodeConfig(relay, shell, noRelay, noMDNS, directPort)
	cfg.SkipDaemonLock = true
	cfg.SignalOpener = d.signalOpener
	cfg.Log = d.nodeLog
	cfg.BusyCheck = d.isDeviceBusy
	if d.cfg.PanelPortSet && d.cfg.PanelPortOverride > 0 {
		cfg.ExtraDaemonArgs = append(cfg.ExtraDaemonArgs, "--port", strconv.Itoa(d.cfg.PanelPortOverride))
	}
	if d.cfg.NoPanel {
		cfg.ExtraDaemonArgs = append(cfg.ExtraDaemonArgs, "--no-panel")
	}
	if d.cfg.LogPath != "" {
		cfg.ExtraDaemonArgs = append(cfg.ExtraDaemonArgs, "--log", d.cfg.LogPath)
	}
	cfg.OnDirectListener = func(l *listener.Listener) {
		d.sigGrace.attach(l)
	}
	return cfg
}

// ── Node Subsystem ──────────────────────────────────────────────────────────

func (d *daemonSupervisor) isNodeRunning() bool {
	d.nodeMu.Lock()
	defer d.nodeMu.Unlock()
	return d.nodeRunning
}

func (d *daemonSupervisor) startNode(applyOverrides bool) {
	d.nodeOpMu.Lock()
	defer d.nodeOpMu.Unlock()
	d.startNodeLocked(applyOverrides)
}

func (d *daemonSupervisor) startNodeLocked(applyOverrides bool) {
	d.nodeMu.Lock()
	if d.nodeRunning {
		d.nodeMu.Unlock()
		return
	}
	cfg := d.buildNodeConfig(applyOverrides)
	if p, _ := prefs.Load(env.DataDir()); p.SSHConfig {
		if _, err := node.InstallSSHConfig(cfg); err != nil {
			fmt.Fprintf(d.nodeLog, "ssh config: %v\n", err)
		}
	}
	nodeCtx, nodeCancel := context.WithCancel(d.ctx)
	nodeDone := make(chan struct{})
	d.nodeRunning = true
	d.nodeCancel = nodeCancel
	d.nodeDone = nodeDone
	d.nodeMu.Unlock()

	go func() {
		defer close(nodeDone)
		err := runNode(nodeCtx, cfg)

		d.nodeMu.Lock()
		if d.nodeDone == nodeDone {
			d.nodeRunning = false
			d.nodeCancel = nil
			d.nodeDone = nil
		}
		d.nodeMu.Unlock()
		d.syncSignalMux()

		// If Node was cancelled intentionally (via stopNode / reloadNode / daemon shutdown),
		// do not disturb the supervisor.
		if nodeCtx.Err() != nil {
			return
		}
		if err != nil {
			fmt.Fprintf(d.nodeLog, "node exited: %v\n", err)
			fmt.Fprintln(d.stderr, err)
		}
		// If Device is still running, keep the daemon alive for Device.
		if d.isDeviceRunning() {
			return
		}
		// Node-only daemon whose node loop terminated on its own: propagate exit code
		// and stop the supervisor cleanly.
		code := 0
		if err != nil {
			var fatal *node.FatalError
			var running *node.DaemonRunningError
			if !errors.As(err, &fatal) && !errors.As(err, &running) {
				code = exitErr
			}
		}
		d.exitCodeMu.Lock()
		d.exitCode = code
		d.hasExit = true
		d.exitCodeMu.Unlock()
		d.cancel()
	}()
}

func (d *daemonSupervisor) stopNode() {
	d.nodeOpMu.Lock()
	defer d.nodeOpMu.Unlock()
	d.stopNodeLocked()
}

func (d *daemonSupervisor) stopNodeLocked() {
	d.nodeMu.Lock()
	if !d.nodeRunning {
		d.nodeMu.Unlock()
		return
	}
	cancel := d.nodeCancel
	done := d.nodeDone
	d.nodeRunning = false
	d.nodeCancel = nil
	d.nodeDone = nil
	d.nodeMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		timeout := nodeStopTimeout
		if timeout <= 0 {
			timeout = 5 * time.Second
		}
		select {
		case <-done:
		case <-time.After(timeout):
			fmt.Fprintf(d.nodeLog, "node shutdown timed out after %s; proceeding\n", timeout)
		}
	}
	d.syncSignalMux()
}

func (d *daemonSupervisor) reloadNode() {
	d.nodeOpMu.Lock()
	defer d.nodeOpMu.Unlock()
	d.stopNodeLocked()
	d.startNodeLocked(false)
}

// ── Device Subsystem ────────────────────────────────────────────────────────

func (d *daemonSupervisor) isDeviceRunning() bool {
	d.devMu.Lock()
	defer d.devMu.Unlock()
	return d.devRunning
}

func (d *daemonSupervisor) activeDeviceRuntime() *upRuntime {
	d.devMu.Lock()
	defer d.devMu.Unlock()
	if !d.devRunning {
		return nil
	}
	return d.devRT
}

func (d *daemonSupervisor) activeProxyHandler() *webproxy.Handler {
	d.devMu.Lock()
	defer d.devMu.Unlock()
	if !d.devRunning {
		return nil
	}
	return d.devProxy
}

func (d *daemonSupervisor) isDeviceBusy() bool {
	d.devMu.Lock()
	if !d.devRunning {
		d.devMu.Unlock()
		return false
	}
	exitSrv := d.devExitSrv
	exitClient := d.devExitClient
	proxy := d.devProxy
	d.devMu.Unlock()

	if exitSrv != nil && exitSrv.ActiveConns() > 0 {
		return true
	}
	if exitClient != nil && exitClient.ActiveStreams() > 0 {
		return true
	}
	if proxy != nil && proxy.ActiveConns() > 0 {
		return true
	}
	return false
}

func (d *daemonSupervisor) startDevice() error {
	if isWindowsSystemDaemon() {
		return errors.New(windowsSystemDeviceErr)
	}
	if d.cfg.NoPanel {
		return errors.New(noPanelDeviceErr)
	}
	if d.panelPort == 0 {
		return errors.New(panelUnavailableErr)
	}

	d.devMu.Lock()
	defer d.devMu.Unlock()
	if d.devRunning {
		return nil
	}

	initialPrefs, _ := prefs.Load(env.DataDir())
	relay := d.effectiveRelay()
	actualPort := d.panelPort
	if actualPort == 0 {
		actualPort = d.effectivePanelPort()
	}
	actualAddr := d.panelAddr
	if actualAddr == "" {
		actualAddr = net.JoinHostPort("127.0.0.1", strconv.Itoa(actualPort))
	}

	var exitSrvPtr atomic.Pointer[exit.MixedServer]
	onBypassIP := func(ip netip.Addr) {
		if srv := exitSrvPtr.Load(); srv != nil {
			srv.AddBypassIP(ip)
		}
	}

	exitPort := upExitPort(actualPort)
	exitCfg := newUpExitClientConfig(relay, d.deviceLog, onBypassIP)
	exitClient := exit.NewClient(exitCfg)

	rt := newUpRuntime(actualAddr, actualPort, exitClient, upDaemonConfig{
		Addr:    actualAddr,
		Relay:   relay,
		LogPath: d.logPath,
	}, d.ring, d.deviceLog, initialPrefs.Web.Enabled)
	rt.persistPrefs = d.persistPrefs
	rt.roomCache = d.roomCache

	proxyHandler, err := upNewProxyHandler(webproxy.Config{
		Addr:           actualAddr,
		Log:            d.deviceLog,
		RewriteRules:   initialPrefs.Web.Rewrite,
		OnHostRejected: rt.recordRewritePrompt,
	}, http.NotFoundHandler())
	if err != nil {
		_ = exitClient.Close()
		return fmt.Errorf("proxy handler: %w", err)
	}
	proxyHandler.SetEnabled(true)
	rt.proxy = proxyHandler

	exitSrv, exitLn, err := setupUpExitServer(exitPort, exitClient, proxyHandler, d.deviceLog, d.stderr)
	if err != nil {
		_ = proxyHandler.Close()
		_ = exitClient.Close()
		return err
	}
	exitSrvPtr.Store(exitSrv)
	rt.exitSrv = exitSrv
	actualExitAddr := exitLn.Addr().String()
	rt.exitAddr = actualExitAddr
	proxyHandler.SetPACProxyAddr(actualExitAddr)

	restoreExclude := excludeUpSelfProxy(actualExitAddr)

	if initialPrefs.Web.Enabled {
		rt.applyInitialPAC()
	}

	exitErrDone := make(chan struct{})
	go func() {
		defer close(exitErrDone)
		if err := exitSrv.Serve(exitLn); err != nil {
			fmt.Fprintf(d.deviceLog, "exit proxy stopped: %v\n", err)
		}
	}()

	d.devRunning = true
	d.devRT = rt
	d.devExitSrv = exitSrv
	d.devExitClient = exitClient
	d.devProxy = proxyHandler
	d.devRestoreExclude = restoreExclude
	d.devExitErrDone = exitErrDone

	fmt.Fprintf(d.deviceLog, "tunn up: listening on http://%s (pac %s, exit %s, web=%v, relay=%s)\n",
		actualAddr, rt.pacURL(), actualExitAddr, initialPrefs.Web.Enabled, relay)

	go d.syncSignalMux()
	return nil
}

func (d *daemonSupervisor) stopDevice(restorePAC bool) (restored, skipped []string, err error) {
	d.devMu.Lock()
	if !d.devRunning {
		d.devMu.Unlock()
		if restorePAC {
			return upRestorePAC(upPACStatePath())
		}
		return nil, nil, nil
	}
	rt := d.devRT
	exitSrv := d.devExitSrv
	exitClient := d.devExitClient
	proxyHandler := d.devProxy
	restoreExclude := d.devRestoreExclude
	exitErrDone := d.devExitErrDone

	d.devRunning = false
	d.devRT = nil
	d.devExitSrv = nil
	d.devExitClient = nil
	d.devProxy = nil
	d.devRestoreExclude = nil
	d.devExitErrDone = nil
	d.devMu.Unlock()

	close(rt.shutdownCh)

	if exitSrv != nil {
		_ = exitSrv.Close()
	}
	if exitClient != nil {
		_ = exitClient.Close()
	}
	if exitErrDone != nil {
		select {
		case <-exitErrDone:
		case <-time.After(upShutdownWait):
		}
	}
	if proxyHandler != nil {
		_ = proxyHandler.Close()
	}
	if restoreExclude != nil {
		restoreExclude()
	}

	if restorePAC {
		rt.webMu.Lock()
		restored, skipped, err = upRestorePAC(upPACStatePath())
		if err != nil {
			fmt.Fprintf(d.deviceLog, "restore system PAC failed: %v\n", err)
		} else if len(restored) > 0 {
			fmt.Fprintf(d.deviceLog, "restored system PAC on %s\n", strings.Join(restored, ", "))
		}
		rt.webMu.Unlock()
	}

	fmt.Fprintf(d.deviceLog, "device subsystem stopped\n")
	d.syncSignalMux()
	return restored, skipped, err
}

// ── Built-in SignalMux ──────────────────────────────────────────────────────

func (d *daemonSupervisor) syncSignalMux() {
	d.sigOpMu.Lock()
	defer d.sigOpMu.Unlock()

	for {
		if d.ctx.Err() != nil {
			return
		}
		allowSSH := d.isDeviceRunning()
		uplinkReady := d.signalOpener.Available()
		wantActive := allowSSH || uplinkReady

		d.sigMu.Lock()
		if d.sigClosed {
			d.sigMu.Unlock()
			return
		}
		if !wantActive {
			if !d.sigRunning {
				d.sigMu.Unlock()
				return
			}
			cancel := d.sigCancel
			done := d.sigDone
			d.sigRunning = false
			d.sigCancel = nil
			d.sigDone = nil
			d.sigMu.Unlock()
			if cancel != nil {
				cancel()
			}
			if done != nil {
				select {
				case <-done:
				case <-time.After(upShutdownWait):
				}
			}
			continue
		}

		// Already running with matching AllowSSHFallback mode -> keep running.
		if d.sigRunning && d.sigAllowSSH == allowSSH {
			d.sigMu.Unlock()
			return
		}

		// Stop old instance before re-evaluating desired state.
		if d.sigRunning {
			oldCancel := d.sigCancel
			oldDone := d.sigDone
			d.sigRunning = false
			d.sigCancel = nil
			d.sigDone = nil
			d.sigMu.Unlock()
			if oldCancel != nil {
				oldCancel()
			}
			if oldDone != nil {
				select {
				case <-oldDone:
				case <-time.After(upShutdownWait):
				}
			}
			continue
		}

		sigCtx, sigCancel := context.WithCancel(d.ctx)
		sigDone := make(chan struct{})
		d.sigRunning = true
		d.sigAllowSSH = allowSSH
		d.sigCancel = sigCancel
		d.sigDone = sigDone
		d.sigMu.Unlock()

		relay := d.effectiveRelay()
		go func() {
			defer close(sigDone)
			_ = upRunSignal(sigCtx, cli.SignalProxyConfig{
				Relay:            relay,
				SSH:              strings.Fields(os.Getenv("TUNN_SSH")),
				Log:              d.panelLog,
				OpenUplink:       d.signalOpener.OpenSignalStream,
				UplinkReady:      d.signalOpener.Available,
				AllowSSHFallback: allowSSH,
			})
			d.sigMu.Lock()
			if d.sigDone == sigDone {
				d.sigRunning = false
				d.sigCancel = nil
				d.sigDone = nil
			}
			d.sigMu.Unlock()
		}()
		return
	}
}

func (d *daemonSupervisor) stopSignalMux() {
	d.sigOpMu.Lock()
	defer d.sigOpMu.Unlock()

	d.sigMu.Lock()
	d.sigClosed = true
	cancel := d.sigCancel
	done := d.sigDone
	d.sigRunning = false
	d.sigCancel = nil
	d.sigDone = nil
	d.sigMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(upShutdownWait):
		}
	}
}

// ── Control Plane HTTP Handlers ─────────────────────────────────────────────

func (d *daemonSupervisor) buildMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/status", d.handleStatus)
	mux.HandleFunc("/v1/logs", d.handleLogs)
	mux.HandleFunc("/v1/web", d.handleDeviceWeb)
	mux.HandleFunc("/v1/web/rewrite", d.handleDeviceWebRewrite)
	mux.HandleFunc("/v1/web/rewrite-prompt", d.handleDeviceWebRewritePrompt)
	mux.HandleFunc("/v1/exit", d.handleDeviceExit)
	mux.HandleFunc("/v1/ping", d.handlePing)
	mux.HandleFunc("/v1/node/start", d.handleNodeStart)
	mux.HandleFunc("/v1/node/stop", d.handleNodeStop)
	mux.HandleFunc("/v1/node/reload", d.handleNodeReload)
	mux.HandleFunc("/v1/device/start", d.handleDeviceStart)
	mux.HandleFunc("/v1/device/stop", d.handleDeviceStop)
	mux.HandleFunc("/v1/daemon/shutdown", d.handleDaemonShutdown)

	sub, err := fs.Sub(uiFS, "webui/dist")
	if err != nil {
		panic(err)
	}
	mux.Handle("/", newWebUIHandler(sub))
	return mux
}

const (
	selfNodeCacheTTL      = 5 * time.Second
	selfNodeEmptyCacheTTL = 1 * time.Second
)

func (d *daemonSupervisor) selfNodeName() string {
	now := time.Now()
	d.selfNodeMu.Lock()
	if !d.selfNodeAt.IsZero() {
		ttl := selfNodeCacheTTL
		if d.selfNodeCache == "" {
			ttl = selfNodeEmptyCacheTTL
		}
		if now.Sub(d.selfNodeAt) < ttl {
			name := d.selfNodeCache
			d.selfNodeMu.Unlock()
			return name
		}
	}
	d.selfNodeMu.Unlock()

	name := localNodeName()
	d.selfNodeMu.Lock()
	d.selfNodeCache = name
	d.selfNodeAt = now
	d.selfNodeMu.Unlock()
	return name
}

func (d *daemonSupervisor) cachedRoomRoles() *roomRoles {
	return d.roomCache.cachedRoles(d.ctx, d.effectiveRelay())
}

func (d *daemonSupervisor) refreshRoomRolesAsync() {
	d.roomCache.refreshAsync(d.ctx, d.effectiveRelay())
}

func (d *daemonSupervisor) buildStatusReport() statusReport {
	st := node.Status(statusConfig())
	nodeRunning := d.isNodeRunning()
	if !nodeRunning {
		st.Running = false
		st.PID = 0
		st.State = ""
		st.LastError = ""
		st.RetryIn = ""
		st.InboundSessions = nil
	} else {
		st.Running = true
		if st.PID == 0 {
			st.PID = os.Getpid()
		}
	}

	relay := d.effectiveRelay()
	var dev deviceStatus
	if rt := d.activeDeviceRuntime(); rt != nil {
		dev = rt.deviceStatus()
		dev.Installed = st.Mode != "none" && st.Mode != "detached"
		dev.Mode = st.Mode
		dev.UnitPath = st.UnitPath
		dev.LogPath = d.logPath
	} else {
		dev = stoppedDeviceStatus(d.panelAddr, d.panelPort, relay, d.logPath, st)
	}

	var notesPath string
	if cfgDir := env.ConfigDir(); cfgDir != "" {
		notesPath = filepath.Join(cfgDir, "NOTES.md")
	}
	return statusReport{
		DaemonStatus:  st,
		Relay:         relay,
		PanelPort:     d.panelPort,
		NodeEnabled:   nodeRunning,
		DeviceEnabled: d.isDeviceRunning(),
		RoomRoles:     d.cachedRoomRoles(),
		NotesPath:     notesPath,
		Device:        dev,
	}
}

func (d *daemonSupervisor) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rep := d.buildStatusReport()
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(&rep)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

func (d *daemonSupervisor) handleLogs(w http.ResponseWriter, r *http.Request) {
	serveLogRing(w, r, d.ring, d.shutdownCh)
}

func (d *daemonSupervisor) handleDeviceWeb(w http.ResponseWriter, r *http.Request) {
	rt := d.activeDeviceRuntime()
	if rt == nil {
		writeJSONError(w, http.StatusConflict, "device subsystem is stopped")
		return
	}
	rt.handleWeb(w, r)
}

func (d *daemonSupervisor) handleDeviceWebRewrite(w http.ResponseWriter, r *http.Request) {
	rt := d.activeDeviceRuntime()
	if rt == nil {
		writeJSONError(w, http.StatusConflict, "device subsystem is stopped")
		return
	}
	rt.handleWebRewrite(w, r)
}

func (d *daemonSupervisor) handleDeviceWebRewritePrompt(w http.ResponseWriter, r *http.Request) {
	rt := d.activeDeviceRuntime()
	if rt == nil {
		writeJSONError(w, http.StatusConflict, "device subsystem is stopped")
		return
	}
	rt.handleWebRewritePrompt(w, r)
}

func (d *daemonSupervisor) handleDeviceExit(w http.ResponseWriter, r *http.Request) {
	rt := d.activeDeviceRuntime()
	if rt == nil {
		switch r.Method {
		case http.MethodGet:
			refresh := r.URL.Query().Get("refresh")
			force := refresh == "1" || strings.EqualFold(refresh, "true")
			nodes, nodesErr := d.roomCache.refreshNodes(r.Context(), d.effectiveRelay(), force)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(exitStatus{
				Enabled:         false,
				Status:          "idle",
				Nodes:           nodes,
				NodesFetchError: nodesErr,
			})
			return
		case http.MethodPost:
			writeJSONError(w, http.StatusConflict, "device subsystem is stopped")
			return
		default:
			w.Header().Set("Allow", "GET, POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
	}
	rt.handleExit(w, r)
}

func (d *daemonSupervisor) handlePing(w http.ResponseWriter, r *http.Request) {
	relay := d.effectiveRelay()
	d.pingRT.pingMu.Lock()
	d.pingRT.relay = relay
	d.pingRT.pingMu.Unlock()
	d.pingRT.handlePing(w, r)
}

func (d *daemonSupervisor) persistPrefs(mutate func(*prefs.Prefs)) error {
	d.prefsMu.Lock()
	defer d.prefsMu.Unlock()
	dataDir := env.DataDir()
	p, err := prefs.Load(dataDir)
	if err != nil {
		return err
	}
	mutate(&p)
	return prefs.Save(dataDir, p)
}

func (d *daemonSupervisor) handleNodeStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isUnixSocketRequest(r.Context()) {
		writeJSONError(w, http.StatusForbidden, "forbidden: node lifecycle is only allowed over daemon.sock")
		return
	}
	if err := d.persistPrefs(func(p *prefs.Prefs) { p.Node.Enabled = true }); err != nil {
		fmt.Fprintf(d.nodeLog, "save prefs on node start failed: %v\n", err)
	}
	d.startNode(false)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]bool{"running": true})
}

func (d *daemonSupervisor) handleNodeStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isUnixSocketRequest(r.Context()) {
		writeJSONError(w, http.StatusForbidden, "forbidden: node lifecycle is only allowed over daemon.sock")
		return
	}
	if err := d.persistPrefs(func(p *prefs.Prefs) { p.Node.Enabled = false }); err != nil {
		fmt.Fprintf(d.nodeLog, "save prefs on node stop failed: %v\n", err)
	}
	d.stopNode()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]bool{"running": false})
}

func (d *daemonSupervisor) handleNodeReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isUnixSocketRequest(r.Context()) {
		writeJSONError(w, http.StatusForbidden, "forbidden: node lifecycle is only allowed over daemon.sock")
		return
	}
	d.reloadNode()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]bool{"running": true})
}

func (d *daemonSupervisor) handleDeviceStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isUnixSocketRequest(r.Context()) {
		writeJSONError(w, http.StatusForbidden, "forbidden: device lifecycle is only allowed over daemon.sock")
		return
	}
	if err := d.startDevice(); err != nil {
		code := http.StatusInternalServerError
		if err.Error() == windowsSystemDeviceErr || err.Error() == noPanelDeviceErr || err.Error() == panelUnavailableErr {
			code = http.StatusConflict
		}
		writeJSONError(w, code, err.Error())
		return
	}
	if err := d.persistPrefs(func(p *prefs.Prefs) { p.Device.Enabled = true }); err != nil {
		fmt.Fprintf(d.deviceLog, "save prefs on device start failed: %v\n", err)
	}
	var exitAddr string
	if rt := d.activeDeviceRuntime(); rt != nil {
		exitAddr = rt.exitAddr
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(deviceStartResp{
		Running:    true,
		Listen:     d.panelAddr,
		ExitListen: exitAddr,
	})
}

func (d *daemonSupervisor) handleDeviceStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isUnixSocketRequest(r.Context()) {
		writeJSONError(w, http.StatusForbidden, "forbidden: device lifecycle is only allowed over daemon.sock")
		return
	}
	restored, skipped, err := d.stopDevice(true)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := d.persistPrefs(func(p *prefs.Prefs) { p.Device.Enabled = false }); err != nil {
		fmt.Fprintf(d.deviceLog, "save prefs on device stop failed: %v\n", err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(deviceStopResp{
		Running:  false,
		Restored: restored,
		Skipped:  skipped,
	})
}

func (d *daemonSupervisor) handleDaemonShutdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !isUnixSocketRequest(r.Context()) {
		writeJSONError(w, http.StatusForbidden, "forbidden: daemon shutdown is only allowed over daemon.sock")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]bool{"shutting_down": true})
	go d.cancel()
}
