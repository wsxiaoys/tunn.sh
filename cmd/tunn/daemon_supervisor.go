package main

import (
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
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/usersvc"
	"tunn.sh/internal/webproxy"
	"tunn.sh/internal/x/link/listener"
	"tunn.sh/pkg/ext"
)

func withUnixSocketContext(next http.Handler) http.Handler {
	return node.WithUnixSocketContext(next)
}

func isUnixSocketRequest(ctx context.Context) bool {
	return node.IsUnixSocketRequest(ctx)
}

const (
	windowsSystemDeviceErr = "device/PAC cannot be enabled under a Windows --system (S4U) service; re-run `tunn connect --session` or install as a non-elevated logon task"
	noPanelDeviceErr       = "device/PAC cannot be enabled when the daemon is running with --no-panel"
	panelUnavailableErr    = "device/PAC cannot be enabled because the panel port was unavailable at daemon startup; restart the daemon with an available --port"
)

var errDaemonShuttingDown = errors.New("daemon is shutting down")

// daemonRoleMode selects which subsystems and control-plane endpoints
// daemonSupervisor hosts.
type daemonRoleMode uint8

const (
	// daemonModeUnified hosts the full `tunn _daemon` service: PID lock,
	// daemon.sock, optional TCP panel, legacy tunn-up cleanup, and Node/Device
	// subsystems per prefs.json.
	daemonModeUnified daemonRoleMode = iota
	// daemonModeForegroundDevice hosts standalone foreground `tunn up -f`:
	// Device-only, required TCP panel, no PID lock or daemon.sock contention,
	// and restores OS PAC on shutdown.
	daemonModeForegroundDevice
	// daemonModeForegroundNode hosts standalone foreground `tunn connect -f`:
	// Node-only, PID lock, daemon.sock (with 409 on prefs-mutating routes), no TCP panel, and refreshes
	// ~/.ssh/config only when prefs.json already exists.
	daemonModeForegroundNode
)

// daemonSupervisorConfig configures the unified `tunn _daemon` supervisor and
// its foreground single-role modes (`tunn up -f`, `tunn connect -f`).
type daemonSupervisorConfig struct {
	Mode                   daemonRoleMode
	RelayOverride          string
	RelaySet               bool
	ShellOverride          string
	ShellSet               bool
	PeerRelayOverride      bool
	PeerRelaySet           bool
	MDNSOverride           bool
	MDNSSet                bool
	DirectPortOverride     int
	NoSSHIdentityOverride  bool
	NoSSHIdentitySet       bool
	HasLocalDeviceOverride bool
	HasLocalDeviceSet      bool
	PanelPortOverride      int
	PanelPortSet           bool
	PanelListenAddr        string // optional explicit TCP bind addr (e.g. "127.0.0.1:0" in tests)
	NoPanel                bool
	LogPath                string
	SkipLogFile            bool // skip opening rotating log file (e.g. `connect -f` logging to stderr)
	ExtraLog               io.Writer
	Deps                   daemonDeps
	OnReady                func(panelAddr, sockPath string)
	OnShutdown             func()
}

type daemonSupervisor struct {
	cfg         daemonSupervisorConfig
	deps        daemonDeps
	goos        string
	defaultPort int
	ctx         context.Context
	cancel      context.CancelFunc
	shutdownCh  chan struct{}
	stderr      io.Writer
	logPath     string

	ring      *logRing
	nodeLog   io.Writer
	deviceLog io.Writer
	panelLog  io.Writer
	exposeLog io.Writer

	panelAddr    string
	panelPort    int
	sockPath     string
	binarySHA256 string

	// Diagnostic ping handler (available even when Device is stopped).
	pingRT *upRuntime

	// Serializes prefs.json read-modify-write operations across LocalAPI handlers.
	// Leaf lock: never acquire subsystem locks (nodeOpMu/nodeMu/devOpMu/devMu/
	// exposeOpMu/exposeSup.mu) while holding prefsMu.
	prefsMu sync.Mutex

	// Subsystem operation locks. Total lock order across subsystems when
	// multiple op locks are held (e.g. zero-subsystem teardown):
	//   nodeOpMu -> devOpMu -> exposeOpMu -> {nodeMu, devMu, exposeSup.mu, prefsMu}.

	// Node subsystem state. Lock order: nodeOpMu -> nodeMu / prefsMu.
	nodeOpMu     sync.Mutex
	nodeMu       sync.Mutex
	nodeRunning  bool
	nodeCancel   context.CancelFunc
	nodeDone     chan struct{}
	signalOpener *node.SignalOpener
	liveState    *node.LiveState
	extHost      *ext.Host
	uplink       *node.UplinkHub
	sigGrace     *resumeGraceSignal

	// Device subsystem state. Lock order: devOpMu -> devMu -> prefsMu.
	devOpMu           sync.Mutex
	devMu             sync.Mutex
	devRunning        bool
	devRT             *upRuntime
	devExitSrv        *exit.MixedServer
	devExitClient     *exit.Client
	devProxy          *webproxy.Handler
	devRestoreExclude func()
	devExitErrDone    chan struct{}

	// Expose subsystem state (daemon-managed `ssh -R` reverse tunnels).
	// Lock order: exposeOpMu -> exposeSup.mu / prefsMu.
	exposeOpMu sync.Mutex
	exposeSup  *exposeSupervisor

	// Extension supervisor & pre-0.1 auto-updater (unified mode).
	extSup     *extSupervisor
	extUpdater *extAutoUpdater

	// Built-in SignalMux state.
	sigOpMu     sync.Mutex
	sigMu       sync.Mutex
	sigClosed   bool
	sigRunning  bool
	sigAllowSSH bool
	sigRelay    string
	sigCancel   context.CancelFunc
	sigDone     chan struct{}
	sigWake     chan struct{}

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

	// Supervisor-owned self-upgrade handoff armed by node.Config.OnUpgradeReady.
	upgradeMu         sync.Mutex
	pendingUpgradeBin string
	pendingUpgradeCfg node.Config
	explicitShutdown  bool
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
	deps := cfg.Deps.resolve()
	stateDir := env.StateDir()

	var releaseLockOnce sync.Once
	var daemonLock *node.DaemonLock
	releaseLock := func() {
		releaseLockOnce.Do(func() {
			if daemonLock != nil {
				daemonLock.Release()
			}
		})
	}
	if cfg.Mode != daemonModeForegroundDevice {
		lock, err := node.LockDaemon(stateDir)
		if err != nil {
			fmt.Fprintln(stderr, err)
			var running *node.DaemonRunningError
			if errors.As(err, &running) {
				return 0
			}
			return exitErr
		}
		daemonLock = lock
		defer releaseLock()
		selfupdate.CleanupStaleBackups(env.CacheDir())
	}

	watchCtx := parentCtx
	var stopEventWatchOnce sync.Once
	var stopEventWatchFn func()
	stopEventWatch := func() {
		stopEventWatchOnce.Do(func() {
			if stopEventWatchFn != nil {
				stopEventWatchFn()
			}
		})
	}
	if cfg.Mode != daemonModeForegroundDevice {
		watchCtx, stopEventWatchFn = node.WatchStopEvent(parentCtx, stateDir)
		defer stopEventWatch()
	}

	ctx, cancel := context.WithCancel(watchCtx)
	defer cancel()

	logPath := cfg.LogPath
	if logPath == "" && !cfg.SkipLogFile {
		logPath = daemonLogFilePath()
	}

	ring := newLogRing(upLogRingCap)
	var fileWriters []io.Writer
	var logFile io.Closer
	if logPath != "" && !cfg.SkipLogFile {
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
	var closeLogOnce sync.Once
	closeLog := func() {
		closeLogOnce.Do(func() {
			if logFile != nil {
				_ = logFile.Close()
			}
		})
	}
	defer closeLog()

	sockPath := ""
	if cfg.Mode == daemonModeUnified || cfg.Mode == daemonModeForegroundNode {
		sockPath = daemonSockPath()
	}

	uplink := node.NewUplinkHub()
	extHost := ext.NewHost(ext.HostOptions{
		OnConnect:    uplink.OnExtConnect,
		OnDisconnect: uplink.OnExtDisconnect,
	})
	uplink.SetExtHost(extHost)

	goos := appDeps.effectiveGOOS()
	defaultPort := appDeps.effectiveDefaultPort()
	binarySHA256 := currentExecutableSHA256(appDeps.effectiveExecutable())

	d := &daemonSupervisor{
		cfg:          cfg,
		deps:         deps,
		goos:         goos,
		defaultPort:  defaultPort,
		ctx:          ctx,
		cancel:       cancel,
		shutdownCh:   make(chan struct{}),
		stderr:       stderr,
		logPath:      logPath,
		ring:         ring,
		nodeLog:      ring.TaggedWriter(logSourceNode, fileOut),
		deviceLog:    ring.TaggedWriter(logSourceDevice, fileOut),
		panelLog:     ring.TaggedWriter(logSourcePanel, fileOut),
		exposeLog:    ring.TaggedWriter(logSourceExpose, fileOut),
		sockPath:     sockPath,
		binarySHA256: binarySHA256,
		signalOpener: node.NewSignalOpener(),
		liveState:    node.NewLiveState(),
		extHost:      extHost,
		uplink:       uplink,
		sigGrace:     newResumeGraceSignal(stderr),
	}
	defer d.sigGrace.Stop()

	d.roomCache = newRoomInfoCache(d.shutdownCh, d.effectiveRelay, d.deps.FetchRoomInfo, d.deps.LocalNodeName)
	d.roomCache.setOnNodesUpdate(func(nodes []exitNodeInfo, prevOnlineSince map[string]time.Time) {
		d.devMu.Lock()
		ec := d.devExitClient
		d.devMu.Unlock()
		reconcileExitClientWithRoomNodes(ec, nodes, prevOnlineSince)
	})
	if cfg.Mode == daemonModeUnified {
		d.exposeSup = newExposeSupervisor(ctx, exposeSupervisorConfig{
			Relay:     d.effectiveRelay,
			DataDir:   env.DataDir,
			Log:       d.exposeLog,
			OnRevoked: d.handleExposeRevoked,
			Start:     d.deps.ExposeStart,
			Netmon:    d.deps.ExposeNetmon,
		})
	}
	if cfg.Mode == daemonModeUnified {
		d.extSup = newExtSupervisor(ctx, extSupervisorConfig{
			SockPath:       d.sockPath,
			GOOS:           d.goos,
			Ring:           d.ring,
			FileOut:        fileOut,
			Start:          d.deps.ExtStart,
			InitialBackoff: d.deps.ExtInitialBackoff,
			StopGrace:      d.deps.ExtStopGrace,
		})
		d.extUpdater = newExtAutoUpdater(ctx, d.extSup, d.isNodeRunning, d.deps.ExtHTTPClient, d.deps.ExtQuietCheck, d.nodeLog)
	}

	d.pingRT = &upRuntime{
		relay:        d.effectiveRelay(),
		logw:         d.panelLog,
		deps:         d.deps,
		pingResults:  make(map[string]ping.PingResult),
		pingInFlight: make(map[string]*pingCall),
		shutdownCh:   d.shutdownCh,
	}

	d.signalOpener.SetOnChange(func(bool) {
		d.syncSignalMux()
	})

	var legacyMigrated bool
	if cfg.Mode == daemonModeUnified && !cfg.NoPanel {
		legacyMigrated = cleanupLegacyUpService(d.panelLog)
	}

	// Determine initial subsystems for the active role mode.
	var wantNode, wantDevice bool
	var initExpose []prefs.ExposeRule
	switch cfg.Mode {
	case daemonModeForegroundDevice:
		wantDevice = true
	case daemonModeForegroundNode:
		wantNode = true
	default:
		p, _ := prefs.Load(env.DataDir())
		wantNode = p.Node.Enabled
		wantDevice = p.Device.Enabled
		initExpose = p.Expose
		if !wantNode && !wantDevice && len(initExpose) == 0 {
			// No active subsystems in prefs.json (whether emptied or missing):
			// remove any lingering OS autostart service (without signalling self)
			// and exit cleanly (0) so systemd Restart=on-failure / launchd
			// KeepAlive{SuccessfulExit:false} do not loop.
			fmt.Fprintf(d.panelLog, "no active subsystems in prefs; uninstalling service and exiting cleanly\n")
			if _, uerr := d.uninstallService(); uerr != nil {
				fmt.Fprintf(d.panelLog, "uninstall service on idle startup failed: %v\n", uerr)
			}
			return 0
		}
	}

	// Bind Unix control socket ($TUNN_STATE/daemon.sock, owner-only permissions /
	// Windows user-SID NTFS DACLs) in unified and foreground node modes.
	var unixLn net.Listener
	var removeSockOnce sync.Once
	removeSock := func() {
		removeSockOnce.Do(func() {
			if d.sockPath != "" {
				_ = os.Remove(d.sockPath)
			}
		})
	}
	if cfg.Mode == daemonModeUnified || cfg.Mode == daemonModeForegroundNode {
		if err := env.CheckUnixSocketPath(d.sockPath, "TUNN_STATE"); err != nil {
			fmt.Fprintf(stderr, "tunn.sh: _daemon: %v\n", err)
			fmt.Fprintf(d.panelLog, "%v\n", err)
			return exitErr
		}
		sockDir := filepath.Dir(d.sockPath)
		if err := os.MkdirAll(sockDir, 0o700); err != nil {
			fmt.Fprintf(stderr, "tunn.sh: _daemon: socket dir: %v\n", err)
			return exitErr
		}
		if err := ext.SecureSocketDir(sockDir); err != nil {
			fmt.Fprintf(stderr, "tunn.sh: _daemon: secure socket dir %s: %v\n", sockDir, err)
			return exitErr
		}
		_ = os.Remove(d.sockPath)
		var err error
		unixLn, err = net.Listen("unix", d.sockPath)
		if err != nil {
			fmt.Fprintf(stderr, "tunn.sh: _daemon: listen %s: %v\n", d.sockPath, err)
			return exitErr
		}
		if err := ext.SecureSocketFile(d.sockPath); err != nil {
			_ = unixLn.Close()
			_ = os.Remove(d.sockPath)
			fmt.Fprintf(stderr, "tunn.sh: _daemon: secure %s: %v\n", d.sockPath, err)
			return exitErr
		}
		defer removeSock()
	}

	// Optionally bind TCP panel listener (127.0.0.1:<panel_port>).
	var tcpLn net.Listener
	if !cfg.NoPanel && cfg.Mode != daemonModeForegroundNode {
		listenAddr := strings.TrimSpace(cfg.PanelListenAddr)
		if listenAddr == "" {
			listenAddr = net.JoinHostPort("127.0.0.1", strconv.Itoa(d.effectivePanelPort()))
		}
		var err error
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
			if cfg.Mode == daemonModeUnified && !wantDevice && !cfg.PanelPortSet {
				fmt.Fprintf(stderr, "tunn.sh: _daemon: warning: panel listen %s failed (%v); continuing without TCP panel (daemon.sock remains active)\n", listenAddr, err)
				fmt.Fprintf(d.panelLog, "warning: panel listen %s failed (%v); continuing without TCP panel (daemon.sock remains active)\n", listenAddr, err)
				tcpLn = nil
				d.panelAddr = ""
				d.panelPort = 0
			} else {
				if unixLn != nil {
					_ = unixLn.Close()
				}
				fmt.Fprintf(stderr, "tunn.sh: _daemon: listen %s: %v\n", listenAddr, err)
				fmt.Fprintf(d.panelLog, "listen %s: %v\n", listenAddr, err)
				return exitErr
			}
		} else {
			d.panelAddr = tcpLn.Addr().String()
			d.panelPort = tcpLn.Addr().(*net.TCPAddr).Port
		}
	}

	// When the panel binds 127.0.0.1:<actualPort>, best-effort bind a companion
	// IPv6 loopback listener on [::1]:<actualPort> sharing the same http.Server
	// so http://localhost:<port> works even when browsers resolve localhost to ::1.
	var tcpLn6 net.Listener
	if tcpLn != nil {
		if tcpAddr, ok := tcpLn.Addr().(*net.TCPAddr); ok && tcpAddr.IP != nil && tcpAddr.IP.Equal(net.IPv4(127, 0, 0, 1)) {
			tcpLn6 = listenPanelIPv6Companion(net.Listen, d.panelPort, d.panelAddr, d.panelLog)
		}
	}

	var onShutdownOnce sync.Once
	triggerOnShutdown := func() {
		if cfg.OnShutdown != nil {
			onShutdownOnce.Do(cfg.OnShutdown)
		}
	}

	var unixSrv *http.Server
	if unixLn != nil {
		unixSrv = &http.Server{
			Handler:           withUnixSocketContext(d.buildUnixMux()),
			ReadHeaderTimeout: 30 * time.Second,
			ErrorLog:          log.New(d.panelLog, "", 0),
		}
		if cfg.OnShutdown != nil {
			unixSrv.RegisterOnShutdown(triggerOnShutdown)
		}
	}

	var tcpSrv *http.Server
	if tcpLn != nil {
		secured := localSecurityMiddleware(d.panelPort, d.buildPanelMux(), d.selfNodeName)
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
		if cfg.OnShutdown != nil {
			tcpSrv.RegisterOnShutdown(triggerOnShutdown)
		}
	}

	var serveWG sync.WaitGroup
	srvErr := make(chan error, 3)
	if unixSrv != nil && unixLn != nil {
		serveWG.Add(1)
		go func() {
			defer serveWG.Done()
			if err := unixSrv.Serve(unixLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				srvErr <- err
			}
		}()
	}
	if tcpSrv != nil && tcpLn != nil {
		serveWG.Add(1)
		go func() {
			defer serveWG.Done()
			if err := tcpSrv.Serve(tcpLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				srvErr <- err
			}
		}()
	}
	if tcpSrv != nil && tcpLn6 != nil {
		serveWG.Add(1)
		go func() {
			defer serveWG.Done()
			if err := tcpSrv.Serve(tcpLn6); err != nil && !errors.Is(err, http.ErrServerClosed) {
				if d.ctx.Err() == nil {
					fmt.Fprintf(d.panelLog, "warning: IPv6 panel companion listener stopped: %v\n", err)
				}
			}
		}()
	}

	if wantDevice {
		if _, err := d.startDevice(false); err != nil {
			fmt.Fprintf(d.deviceLog, "startup device failed: %v\n", err)
			fmt.Fprintf(stderr, "tunn.sh: _daemon: device: %v\n", err)
			if !wantNode && len(initExpose) == 0 {
				d.shutdown(unixSrv, tcpSrv, false, &serveWG, unixLn, tcpLn, tcpLn6)
				return exitErr
			}
		}
	}
	if wantNode {
		d.startNode(true)
	}
	if len(initExpose) > 0 && d.exposeSup != nil {
		d.exposeSup.Sync(initExpose)
	}

	if unixLn != nil || tcpLn != nil {
		d.refreshRoomRolesAsync()
	}

	fmt.Fprintf(d.panelLog, "daemon ready (sock=%s, panel=%s, node=%v, device=%v, expose=%d, relay=%s)\n",
		d.sockPath, d.panelAddr, wantNode, d.isDeviceRunning(), d.exposeCount(), d.effectiveRelay())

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

	restorePAC := cfg.Mode == daemonModeForegroundDevice && !d.hasPendingUpgrade()
	d.shutdown(unixSrv, tcpSrv, restorePAC, &serveWG, unixLn, tcpLn, tcpLn6)

	upgradeBin, upgradeCfg := d.takePendingUpgrade(watchCtx.Err() == nil && exitCode == 0)
	if upgradeBin != "" {
		// Drain any tracked child processes remaining in internal/node, release
		// signal/socket/stop-event/PID-lock resources, refresh the persisted
		// service unit for unified mode, close daemon.log, and replace the
		// process image.
		d.deps.ReapChildren(5 * time.Second)
		d.sigGrace.Stop()
		removeSock()
		stopEventWatch()
		releaseLock()
		spec := d.upgradeSpec(upgradeCfg, upgradeBin)
		d.deps.RefreshInstall(upgradeCfg, spec)
		envv := node.UpgradeEnv(os.Environ(), upgradeCfg.DirectPort)
		closeLog()
		if err := d.deps.ExecSelf(upgradeBin, spec.Argv, envv); err != nil {
			fmt.Fprintf(stderr, "tunn.sh: _daemon: upgrade exec: %v\n", err)
			return exitErr
		}
		return 0
	}
	return exitCode
}

func listenPanelIPv6Companion(
	listenFn func(network, addr string) (net.Listener, error),
	port int,
	panelAddr string,
	logw io.Writer,
) net.Listener {
	if listenFn == nil {
		listenFn = net.Listen
	}
	if logw == nil {
		logw = io.Discard
	}
	listenAddr6 := net.JoinHostPort("::1", strconv.Itoa(port))
	ln6, err := listenFn("tcp6", listenAddr6)
	if err == nil {
		return ln6
	}
	if isIPv6DisabledErr(err) {
		return nil
	}
	if isAddrInUseErr(err) {
		fmt.Fprintf(logw, "warning: IPv6 panel companion listen %s already in use (%v); continuing on %s\n", listenAddr6, err, panelAddr)
		return nil
	}
	fmt.Fprintf(logw, "warning: IPv6 panel companion listen %s failed (%v); continuing on %s\n", listenAddr6, err, panelAddr)
	return nil
}

func (d *daemonSupervisor) shutdown(unixSrv, tcpSrv *http.Server, restorePAC bool, serveWG *sync.WaitGroup, listeners ...net.Listener) {
	d.cancel()
	close(d.shutdownCh)

	// Close all registered extension sessions (both hijacked yamux sessions and
	// held HTTP/SSE registrations) BEFORE unixSrv.Shutdown so held HTTP/SSE
	// registrations do not stall Shutdown for upShutdownWait (2s).
	if d.extHost != nil {
		_ = d.extHost.Close()
	}

	// Stop and Wait() all supervised extension children cleanly right after
	// extHost.Close() (and well before ExecSelf on self-upgrade) so there are
	// zero Unix zombies, zero dual extension instances racing on POST /v1/ext,
	// and zero Windows locked-binary ReplaceFile failures.
	if d.extSup != nil {
		d.extSup.Close()
	}

	// Drain HTTP listeners first so in-flight handlers (e.g. POST /v1/web)
	// complete cleanly before Device teardown / PAC restore, while shutdownCh
	// already unblocks long-lived SSE/ping/exit handlers.
	shutCtx, shutCancel := context.WithTimeout(context.Background(), upShutdownWait)
	var httpWG sync.WaitGroup
	if tcpSrv != nil {
		httpWG.Add(1)
		go func() {
			defer httpWG.Done()
			if err := tcpSrv.Shutdown(shutCtx); err != nil {
				_ = tcpSrv.Close()
			}
		}()
	}
	if unixSrv != nil {
		httpWG.Add(1)
		go func() {
			defer httpWG.Done()
			if err := unixSrv.Shutdown(shutCtx); err != nil {
				_ = unixSrv.Close()
			}
		}()
	}
	httpWG.Wait()
	shutCancel()
	for _, ln := range listeners {
		if ln != nil {
			_ = ln.Close()
		}
	}
	if serveWG != nil {
		serveWG.Wait()
	}

	// Stop Expose reverse tunnels cleanly so the server unregisters routes promptly.
	d.stopExpose()

	// Stop SignalMux so callers fail fast.
	d.stopSignalMux()

	// Stop Node subsystem cleanly.
	d.stopNode()

	// Stop Device subsystem cleanly.
	// - Foreground `tunn up -f` restores OS PAC on SIGINT/SIGTERM.
	// - Background unified service exit preserves PAC so prefs.Web.Enabled=true
	//   re-applies on restart/upgrade (`POST /v1/device/stop` already restored PAC).
	_, _, _ = d.stopDevice(restorePAC, false)
}

func (d *daemonSupervisor) effectiveRelay() string {
	p, _ := prefs.Load(env.DataDir())
	if d.cfg.Mode == daemonModeUnified {
		return p.EffectiveRelay()
	}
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
	if d.defaultPort >= 1 && d.defaultPort <= 65534 {
		return d.defaultPort
	}
	return prefs.DefaultPanelPort
}

func (d *daemonSupervisor) requestUpgrade(nodeCtx context.Context, bin string, cfg node.Config) error {
	if strings.TrimSpace(bin) == "" {
		return errors.New("empty upgrade binary path")
	}
	if nodeCtx != nil && nodeCtx.Err() != nil {
		return nodeCtx.Err()
	}
	d.upgradeMu.Lock()
	if d.explicitShutdown || d.ctx.Err() != nil {
		d.upgradeMu.Unlock()
		return context.Canceled
	}
	if d.pendingUpgradeBin == "" {
		d.pendingUpgradeBin = bin
		d.pendingUpgradeCfg = cfg
	}
	d.upgradeMu.Unlock()
	d.cancel()
	return nil
}

func (d *daemonSupervisor) hasPendingUpgrade() bool {
	d.upgradeMu.Lock()
	defer d.upgradeMu.Unlock()
	return !d.explicitShutdown && d.pendingUpgradeBin != ""
}

func (d *daemonSupervisor) takePendingUpgrade(allow bool) (string, node.Config) {
	d.upgradeMu.Lock()
	defer d.upgradeMu.Unlock()
	if !allow || d.explicitShutdown || d.pendingUpgradeBin == "" {
		return "", node.Config{}
	}
	bin := d.pendingUpgradeBin
	cfg := d.pendingUpgradeCfg
	d.pendingUpgradeBin = ""
	return bin, cfg
}

func (d *daemonSupervisor) upgradeSpec(cfg node.Config, bin string) usersvc.Spec {
	spec := node.DaemonSpec(cfg, bin)
	spec.Argv = append([]string(nil), spec.Argv...)
	if d.cfg.PanelPortSet && d.cfg.PanelPortOverride > 0 {
		spec.Argv = append(spec.Argv, "--port", strconv.Itoa(d.cfg.PanelPortOverride))
	}
	if d.cfg.NoPanel {
		spec.Argv = append(spec.Argv, "--no-panel")
	}
	if d.cfg.LogPath != "" {
		spec.Argv = append(spec.Argv, "--log", d.cfg.LogPath)
	}
	return spec
}

func (d *daemonSupervisor) buildNodeConfig(applyOverrides bool, nodeCtx context.Context) node.Config {
	p, _ := prefs.Load(env.DataDir())
	relay := p.EffectiveRelay()
	shell := p.Node.Shell
	noRelay := !p.Node.PeerRelay
	noMDNS := !p.Node.MDNS
	// direct_port is strictly a runtime deployment/firewall setting
	// (--direct-port > TUNN_DIRECT_PORT > 0), never persisted in prefs.json.
	directPort := d.cfg.DirectPortOverride

	if applyOverrides && d.cfg.Mode != daemonModeUnified {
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
	}

	cfg := nodeConfig(relay, shell, noRelay, noMDNS, directPort)
	cfg.Foreground = d.cfg.Mode == daemonModeForegroundNode
	cfg.HasLocalDevice = p.Device.Enabled
	if applyOverrides && d.cfg.NoSSHIdentitySet {
		cfg.NoSSHIdentity = d.cfg.NoSSHIdentityOverride
	}
	if applyOverrides && d.cfg.HasLocalDeviceSet {
		cfg.HasLocalDevice = d.cfg.HasLocalDeviceOverride || p.Device.Enabled
	}
	cfg.SkipDaemonLock = true
	cfg.SignalOpener = d.signalOpener
	cfg.LiveState = d.liveState
	cfg.ExtHost = d.extHost
	cfg.Uplink = d.uplink
	cfg.Log = d.nodeLog
	cfg.BusyCheck = d.isDeviceBusy
	if d.cfg.Mode == daemonModeUnified {
		upgradeCfg := cfg
		cfg.OnUpgradeReady = func(bin string) error {
			return d.requestUpgrade(nodeCtx, bin, upgradeCfg)
		}
		if d.extUpdater != nil {
			cfg.OnWelcome = d.extUpdater.OnWelcome
			cfg.OnSessionIdle = d.extUpdater.NotifyIdle
		}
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
	nodeCtx, nodeCancel := context.WithCancel(d.ctx)
	cfg := d.buildNodeConfig(applyOverrides, nodeCtx)
	refreshSSH := true
	if d.cfg.Mode == daemonModeForegroundNode {
		if cfg.DataDir == "" {
			refreshSSH = false
		} else if _, err := os.Stat(prefs.Path(cfg.DataDir)); err != nil {
			refreshSSH = false
		}
	}
	if refreshSSH {
		if p, _ := prefs.Load(env.DataDir()); p.SSHConfig {
			freshEnroll := applyOverrides && (d.cfg.NoSSHIdentitySet || d.cfg.HasLocalDeviceSet)
			var sshErr error
			if !freshEnroll && node.IsDefaultSSH(cfg.SSH) {
				_, sshErr = node.EnsureSSHConfigForHostKey(cfg)
			} else {
				_, sshErr = node.InstallSSHConfig(cfg)
			}
			if sshErr != nil {
				fmt.Fprintf(d.nodeLog, "ssh config: %v\n", sshErr)
			}
		}
	}
	nodeDone := make(chan struct{})
	d.nodeRunning = true
	d.nodeCancel = nodeCancel
	d.nodeDone = nodeDone
	d.nodeMu.Unlock()

	if d.extSup != nil {
		p, _ := prefs.Load(env.DataDir())
		d.extSup.Sync(p.Node.Ext)
	}

	go func() {
		defer close(nodeDone)
		err := d.deps.RunNode(nodeCtx, cfg)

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
		// If Device or Expose is still active, keep the daemon alive.
		if d.isDeviceRunning() || d.exposeCount() > 0 {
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
		timeout := d.deps.NodeStopTimeout
		if timeout <= 0 {
			timeout = 5 * time.Second
		}
		select {
		case <-done:
		case <-time.After(timeout):
			fmt.Fprintf(d.nodeLog, "node shutdown timed out after %s; proceeding\n", timeout)
		}
	}
	if d.extUpdater != nil {
		d.extUpdater.NotifyIdle()
	}
	if d.extSup != nil {
		d.extSup.StopAll()
	}
	d.syncSignalMux()
}

func (d *daemonSupervisor) reloadNode() {
	d.nodeOpMu.Lock()
	d.stopNodeLocked()
	d.startNodeLocked(false)
	d.nodeOpMu.Unlock()
	d.syncSignalMux()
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

func (d *daemonSupervisor) isWindowsSystemDaemon() bool {
	return d.goos == "windows" && node.IsSystemTask(env.StateDir())
}

func (d *daemonSupervisor) subsystemSummary() subsystemSummary {
	remaining := d.exposeCount()
	nodeRunning := d.isNodeRunning()
	devRunning := d.isDeviceRunning()
	return subsystemSummary{
		RemainingExpose: remaining,
		NodeRunning:     nodeRunning,
		DeviceRunning:   devRunning,
		AnyActive:       remaining > 0 || nodeRunning || devRunning,
	}
}

func (d *daemonSupervisor) startDevice(persist bool) (string, error) {
	if d.isWindowsSystemDaemon() {
		return "", errors.New(windowsSystemDeviceErr)
	}
	if d.cfg.NoPanel {
		return "", errors.New(noPanelDeviceErr)
	}
	if d.panelPort == 0 {
		return "", errors.New(panelUnavailableErr)
	}

	d.devOpMu.Lock()
	defer d.devOpMu.Unlock()
	if d.ctx.Err() != nil {
		return "", errDaemonShuttingDown
	}

	relay := d.effectiveRelay()

	d.devMu.Lock()
	if d.devRunning {
		if d.devRT != nil && d.devRT.relay == relay {
			if persist {
				if err := d.persistPrefs(func(p *prefs.Prefs) {
					p.Device.Enabled = true
				}); err != nil {
					fmt.Fprintf(d.deviceLog, "save prefs on device start failed: %v\n", err)
				}
			}
			exitAddr := d.devRT.exitAddr
			d.devMu.Unlock()
			return exitAddr, nil
		}
		// Relay changed while Device is running: restart in-place without
		// calling RestorePAC so OS PAC stays intact across the switch.
		d.devMu.Unlock()
		_, _, _ = d.stopDeviceLocked(false, false)
		if d.ctx.Err() != nil {
			return "", errDaemonShuttingDown
		}
		relay = d.effectiveRelay()
		d.devMu.Lock()
	}

	initialPrefs, _ := prefs.Load(env.DataDir())
	actualPort := d.panelPort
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
	exitCfg := newUpExitClientConfig(relay, d.deviceLog, onBypassIP, d.deps.ExitDial)
	exitClient := exit.NewClient(exitCfg)

	rt := newUpRuntime(
		actualAddr,
		exitClient,
		relay,
		d.logPath,
		d.cfg.Mode == daemonModeForegroundDevice,
		d.deviceLog,
		initialPrefs.Web.Enabled,
		d.deps,
	)
	rt.persistPrefs = d.persistPrefs
	rt.roomCache = d.roomCache

	proxyHandler, err := d.deps.NewProxyHandler(webproxy.Config{
		Addr:           actualAddr,
		Dialer:         d.deps.NodeDialer(relay, d.deviceLog, onBypassIP),
		Log:            d.deviceLog,
		RewriteRules:   initialPrefs.Web.Rewrite,
		OnHostRejected: rt.recordRewritePrompt,
	}, http.NotFoundHandler())
	if err != nil {
		_ = exitClient.Close()
		d.devMu.Unlock()
		return "", fmt.Errorf("proxy handler: %w", err)
	}
	rt.proxy = proxyHandler

	exitSrv, exitLn, err := setupUpExitServer(exitPort, exitClient, proxyHandler, d.deps, d.deviceLog, d.stderr)
	if err != nil {
		_ = proxyHandler.Close()
		_ = exitClient.Close()
		d.devMu.Unlock()
		return "", err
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
			if d.cfg.Mode == daemonModeForegroundDevice && d.ctx.Err() == nil {
				fmt.Fprintf(d.stderr, "tunn.sh: _daemon: exit proxy: %v\n", err)
				d.exitCodeMu.Lock()
				d.exitCode = exitErr
				d.hasExit = true
				d.exitCodeMu.Unlock()
				d.cancel()
			}
		}
	}()

	d.devRunning = true
	d.devRT = rt
	d.devExitSrv = exitSrv
	d.devExitClient = exitClient
	d.devProxy = proxyHandler
	d.devRestoreExclude = restoreExclude
	d.devExitErrDone = exitErrDone
	if persist {
		if err := d.persistPrefs(func(p *prefs.Prefs) {
			p.Device.Enabled = true
		}); err != nil {
			fmt.Fprintf(d.deviceLog, "save prefs on device start failed: %v\n", err)
		}
	}
	d.devMu.Unlock()

	fmt.Fprintf(d.deviceLog, "tunn up: listening on http://%s (pac %s, exit %s, web=%v, relay=%s)\n",
		actualAddr, rt.pacURL(), actualExitAddr, initialPrefs.Web.Enabled, relay)

	d.syncSignalMux()
	return actualExitAddr, nil
}

func (d *daemonSupervisor) stopDevice(restorePAC, persist bool) (restored, skipped []string, err error) {
	d.devOpMu.Lock()
	defer d.devOpMu.Unlock()
	return d.stopDeviceLocked(restorePAC, persist)
}

func (d *daemonSupervisor) stopDeviceLocked(restorePAC, persist bool) (restored, skipped []string, err error) {
	d.devMu.Lock()
	if !d.devRunning {
		if persist {
			if perr := d.persistPrefs(func(p *prefs.Prefs) {
				p.Device.Enabled = false
			}); perr != nil {
				fmt.Fprintf(d.deviceLog, "save prefs on device stop failed: %v\n", perr)
			}
		}
		d.devMu.Unlock()
		if restorePAC {
			return d.deps.RestorePAC(upPACStatePath())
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
	if persist {
		if perr := d.persistPrefs(func(p *prefs.Prefs) {
			p.Device.Enabled = false
		}); perr != nil {
			fmt.Fprintf(d.deviceLog, "save prefs on device stop failed: %v\n", perr)
		}
	}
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
		restored, skipped, err = d.deps.RestorePAC(upPACStatePath())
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
		relay := d.effectiveRelay()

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
			cancel, done := d.takeSignalLocked()
			d.sigMu.Unlock()
			waitSignalStopped(cancel, done)
			continue
		}

		// Already running with matching AllowSSHFallback mode and relay -> keep running.
		// If the node uplink is available, nudge the persistent proxy so any
		// reconnect backoff wakes up immediately.
		if d.sigRunning && d.sigAllowSSH == allowSSH && d.sigRelay == relay {
			wake := d.sigWake
			d.sigMu.Unlock()
			if uplinkReady && wake != nil {
				select {
				case wake <- struct{}{}:
				default:
				}
			}
			return
		}

		// Stop old instance before re-evaluating desired state.
		if d.sigRunning {
			oldCancel, oldDone := d.takeSignalLocked()
			d.sigMu.Unlock()
			waitSignalStopped(oldCancel, oldDone)
			continue
		}

		sigCtx, sigCancel := context.WithCancel(d.ctx)
		sigDone := make(chan struct{})
		sigWake := make(chan struct{}, 1)
		d.sigRunning = true
		d.sigAllowSSH = allowSSH
		d.sigRelay = relay
		d.sigCancel = sigCancel
		d.sigDone = sigDone
		d.sigWake = sigWake
		d.sigMu.Unlock()
		go func() {
			defer close(sigDone)
			_ = d.deps.RunSignal(sigCtx, cli.SignalProxyConfig{
				Relay:            relay,
				SSH:              sshresolve.ResolveTargetSSH(sigCtx, strings.Fields(os.Getenv("TUNN_SSH")), ""),
				Log:              d.panelLog,
				OpenUplink:       d.signalOpener.OpenSignalStream,
				UplinkReady:      d.signalOpener.Available,
				AllowSSHFallback: allowSSH,
				Wake:             sigWake,
			})
			d.sigMu.Lock()
			if d.sigDone == sigDone {
				_, _ = d.takeSignalLocked()
			}
			d.sigMu.Unlock()
		}()
		return
	}
}

func (d *daemonSupervisor) takeSignalLocked() (context.CancelFunc, <-chan struct{}) {
	cancel := d.sigCancel
	done := d.sigDone
	d.sigRunning = false
	d.sigRelay = ""
	d.sigCancel = nil
	d.sigDone = nil
	d.sigWake = nil
	return cancel, done
}

func waitSignalStopped(cancel context.CancelFunc, done <-chan struct{}) {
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

func (d *daemonSupervisor) stopSignalMux() {
	d.sigOpMu.Lock()
	defer d.sigOpMu.Unlock()

	d.sigMu.Lock()
	d.sigClosed = true
	cancel, done := d.takeSignalLocked()
	d.sigMu.Unlock()

	waitSignalStopped(cancel, done)
}

// ── Control Plane HTTP Handlers ─────────────────────────────────────────────

func (d *daemonSupervisor) registerCommonPanelRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/v1/status", d.handleStatus)
	mux.HandleFunc("/v1/logs", d.handleLogs)
	mux.HandleFunc("/v1/web", d.withActiveDevice((*upRuntime).handleWeb))
	mux.HandleFunc("/v1/web/rewrite", d.withActiveDevice((*upRuntime).handleWebRewrite))
	mux.HandleFunc("/v1/web/rewrite-prompt", d.withActiveDevice((*upRuntime).handleWebRewritePrompt))
	mux.HandleFunc("/v1/exit", d.handleDeviceExit)
	mux.HandleFunc("/v1/ping", d.handlePing)

	sub, err := fs.Sub(uiFS, "webui/dist")
	if err != nil {
		panic(err)
	}
	mux.Handle("/", newWebUIHandler(sub))
}

// buildPanelMux builds the HTTP mux served over TCP 127.0.0.1:<panel_port>.
// It mounts only the routes used by the embedded web UI and fails closed with
// 403 Forbidden on any other /v1/* path so daemon-only control and extension APIs
// are physically absent from TCP.
func (d *daemonSupervisor) buildPanelMux() *http.ServeMux {
	mux := http.NewServeMux()
	d.registerCommonPanelRoutes(mux)
	forbidden := func(w http.ResponseWriter, _ *http.Request) {
		writeJSONError(w, http.StatusForbidden, "forbidden: only allowed over daemon.sock")
	}
	mux.HandleFunc("/v1/", forbidden)
	mux.HandleFunc("/ext/", forbidden)
	return mux
}

// buildUnixMux builds the HTTP mux served exclusively over $TUNN_STATE/daemon.sock
// (mode 0600): all common panel routes plus daemon-only lifecycle, expose,
// shutdown, and /v1/ext / /ext/* routes.
func (d *daemonSupervisor) rejectInForeground(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.cfg.Mode == daemonModeForegroundNode {
			writeJSONError(w, http.StatusConflict, "prefs-mutating routes are unavailable in foreground mode")
			return
		}
		next(w, r)
	}
}

func (d *daemonSupervisor) buildUnixMux() *http.ServeMux {
	mux := http.NewServeMux()
	d.registerCommonPanelRoutes(mux)
	mux.HandleFunc("/v1/node/start", d.rejectInForeground(d.handleNodeStart))
	mux.HandleFunc("/v1/node/stop", d.rejectInForeground(d.handleNodeStop))
	mux.HandleFunc("/v1/node/reload", d.rejectInForeground(d.handleNodeReload))
	mux.HandleFunc("/v1/device/start", d.rejectInForeground(d.handleDeviceStart))
	mux.HandleFunc("/v1/device/stop", d.rejectInForeground(d.handleDeviceStop))
	mux.HandleFunc("/v1/expose", d.rejectInForeground(d.handleExposeList))
	mux.HandleFunc("/v1/expose/add", d.rejectInForeground(d.handleExposeAdd))
	mux.HandleFunc("/v1/expose/remove", d.rejectInForeground(d.handleExposeRemove))
	mux.HandleFunc("/v1/daemon/shutdown", d.handleDaemonShutdown)
	if d.extHost != nil {
		mux.HandleFunc("/v1/ext", d.extHost.HandleRegister)
		mux.HandleFunc("/ext/", d.extHost.ServeExt)
	}
	mux.HandleFunc("/v1/ext/{name}/start", d.rejectInForeground(d.handleExtStart))
	mux.HandleFunc("/v1/ext/{name}/stop", d.rejectInForeground(d.handleExtStop))
	mux.HandleFunc("/v1/ext/{name}/restart", d.rejectInForeground(d.handleExtRestart))
	if d.uplink != nil {
		mux.HandleFunc("/v1/presence/{key}", d.uplink.HandlePresence)
		mux.HandleFunc("/v1/push", d.uplink.HandlePush)
		mux.HandleFunc("/v1/push/{id}", d.uplink.HandlePushDismiss)
	}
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

	name := ""
	if d.deps.LocalNodeName != nil {
		name = strings.ToLower(strings.TrimSpace(d.deps.LocalNodeName()))
	}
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
	nodeRunning := d.isNodeRunning()
	var st node.DaemonStatus
	if nodeRunning {
		if liveSt, ok := d.liveState.BuildStatus(statusConfig()); ok {
			st = liveSt
		} else {
			st = node.Status(statusConfig())
			st.Running = true
			if st.PID == 0 {
				st.PID = os.Getpid()
			}
			st.Stats = node.SampleStats()
		}
	} else {
		st = node.Status(statusConfig())
		st.Running = false
		st.PID = 0
		st.State = ""
		st.LastError = ""
		st.RetryIn = ""
		st.InboundSessions = nil
		st.Stats = node.SampleStats()
	}

	if d.extHost != nil {
		st.Extensions = d.extHost.Status()
	}
	relay := d.effectiveRelay()
	st.Relay = relay
	var dev deviceStatus
	if rt := d.activeDeviceRuntime(); rt != nil {
		dev = rt.deviceStatus(st)
		dev.LogPath = d.logPath
	} else {
		dev = stoppedDeviceStatus(d.panelAddr, d.panelPort, relay, d.logPath, st)
		if dev.Exit != nil && d.roomCache != nil {
			dev.Exit.Nodes, dev.Exit.NodesFetchError = d.roomCache.cachedNodes(relay)
		}
	}

	var notesPath string
	if cfgDir := env.ConfigDir(); cfgDir != "" {
		notesPath = filepath.Join(cfgDir, "NOTES.md")
	}
	return statusReport{
		DaemonStatus:  st,
		PanelPort:     d.panelPort,
		BinarySHA256:  d.binarySHA256,
		NodeEnabled:   nodeRunning,
		DeviceEnabled: d.isDeviceRunning(),
		RoomRoles:     d.cachedRoomRoles(),
		NotesPath:     notesPath,
		Device:        dev,
		Expose:        d.exposeList(),
	}
}

func (d *daemonSupervisor) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	rep := d.buildStatusReport()
	writeJSON(w, http.StatusOK, &rep)
}

func (d *daemonSupervisor) handleLogs(w http.ResponseWriter, r *http.Request) {
	serveLogRing(w, r, d.ring, d.shutdownCh)
}

func (d *daemonSupervisor) withActiveDevice(fn func(*upRuntime, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rt := d.activeDeviceRuntime()
		if rt == nil {
			writeJSONError(w, http.StatusConflict, "device subsystem is stopped")
			return
		}
		fn(rt, w, r)
	}
}

func (d *daemonSupervisor) handleDeviceExit(w http.ResponseWriter, r *http.Request) {
	rt := d.activeDeviceRuntime()
	if rt == nil {
		switch r.Method {
		case http.MethodGet:
			refresh := r.URL.Query().Get("refresh")
			force := refresh == "1" || strings.EqualFold(refresh, "true")
			nodes, nodesErr := d.roomCache.refreshNodes(r.Context(), d.effectiveRelay(), force)
			writeJSON(w, http.StatusOK, exitStatus{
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
			writeMethodNotAllowed(w, "GET, POST")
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

func (d *daemonSupervisor) updatePrefs(mutate func(*prefs.Prefs) error) error {
	d.prefsMu.Lock()
	defer d.prefsMu.Unlock()
	_, err := prefs.Update(env.DataDir(), mutate)
	return err
}

func (d *daemonSupervisor) persistPrefs(mutate func(*prefs.Prefs)) error {
	return d.updatePrefs(func(p *prefs.Prefs) error {
		mutate(p)
		return nil
	})
}

func (d *daemonSupervisor) uninstallService() ([]string, error) {
	fn := d.deps.UninstallService
	if fn == nil {
		fn = appDeps.Daemon.resolve().UninstallService
	}
	return fn(statusConfig())
}

func (d *daemonSupervisor) handleNodeStart(w http.ResponseWriter, r *http.Request) {
	if !requireUnixPost(w, r, "node lifecycle") {
		return
	}
	d.nodeOpMu.Lock()
	if d.ctx.Err() != nil {
		d.nodeOpMu.Unlock()
		writeJSONError(w, http.StatusServiceUnavailable, errDaemonShuttingDown.Error())
		return
	}
	if err := d.persistPrefs(func(p *prefs.Prefs) {
		p.Node.Enabled = true
	}); err != nil {
		fmt.Fprintf(d.nodeLog, "save prefs on node start failed: %v\n", err)
	}
	d.startNodeLocked(false)
	d.nodeOpMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]bool{"running": true})
}

func (d *daemonSupervisor) handleNodeStop(w http.ResponseWriter, r *http.Request) {
	if !requireUnixPost(w, r, "node lifecycle") {
		return
	}
	d.nodeOpMu.Lock()
	if err := d.persistPrefs(func(p *prefs.Prefs) {
		p.Node.Enabled = false
	}); err != nil {
		fmt.Fprintf(d.nodeLog, "save prefs on node stop failed: %v\n", err)
	}
	d.stopNodeLocked()
	d.nodeOpMu.Unlock()
	writeJSON(w, http.StatusOK, nodeStopResp{
		Running:          false,
		subsystemSummary: d.subsystemSummary(),
	})
}

func (d *daemonSupervisor) handleNodeReload(w http.ResponseWriter, r *http.Request) {
	if !requireUnixPost(w, r, "node lifecycle") {
		return
	}
	d.reloadNode()
	writeJSON(w, http.StatusOK, map[string]bool{"running": true})
}

func (d *daemonSupervisor) handleDeviceStart(w http.ResponseWriter, r *http.Request) {
	if !requireUnixPost(w, r, "device lifecycle") {
		return
	}
	exitAddr, err := d.startDevice(true)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, errDaemonShuttingDown) {
			code = http.StatusServiceUnavailable
		} else if err.Error() == windowsSystemDeviceErr || err.Error() == noPanelDeviceErr || err.Error() == panelUnavailableErr {
			code = http.StatusConflict
		}
		writeJSONError(w, code, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, deviceStartResp{
		Running:    true,
		Listen:     d.panelAddr,
		ExitListen: exitAddr,
	})
}

func (d *daemonSupervisor) handleDeviceStop(w http.ResponseWriter, r *http.Request) {
	if !requireUnixPost(w, r, "device lifecycle") {
		return
	}
	restored, skipped, err := d.stopDevice(true, true)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, deviceStopResp{
		Running:          false,
		Restored:         restored,
		Skipped:          skipped,
		subsystemSummary: d.subsystemSummary(),
	})
}

func (d *daemonSupervisor) handleDaemonShutdown(w http.ResponseWriter, r *http.Request) {
	if !requireUnixPost(w, r, "daemon shutdown") {
		return
	}
	d.upgradeMu.Lock()
	d.explicitShutdown = true
	d.pendingUpgradeBin = ""
	d.upgradeMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]bool{"shutting_down": true})
	go d.cancel()
}

func (d *daemonSupervisor) exposeCount() int {
	if d.exposeSup == nil {
		return 0
	}
	return d.exposeSup.Count()
}

func (d *daemonSupervisor) exposeList() []exposeStatus {
	if d.exposeSup == nil {
		return nil
	}
	return d.exposeSup.List()
}

func (d *daemonSupervisor) stopExpose() {
	if d.exposeSup == nil {
		return
	}
	d.exposeOpMu.Lock()
	d.exposeSup.StopAll()
	d.exposeOpMu.Unlock()
}

// handleExposeRevoked cleans a remotely revoked expose rule out of prefs.json
// without disturbing active node, device, or sibling expose subsystems. When
// revoking the sole expose rule leaves zero active subsystems, it uninstalls
// the OS autostart service (without signalling self) and triggers graceful
// daemon shutdown (exit 0).
func (d *daemonSupervisor) handleExposeRevoked(name string) {
	normName, err := prefs.NormalizeExposeName(name)
	if err != nil {
		return
	}
	// Lock order: nodeOpMu -> devOpMu -> exposeOpMu -> {nodeMu, devMu, exposeSup.mu, prefsMu}.
	// Holding all three subsystem operation locks serializes zero-subsystem
	// teardown against concurrent /v1/node/start, /v1/device/start, and
	// /v1/expose/add calls so an enable racing with revoke either completes
	// first (keeping the daemon alive) or observes d.ctx.Err() != nil and
	// returns 503.
	d.nodeOpMu.Lock()
	defer d.nodeOpMu.Unlock()
	d.devOpMu.Lock()
	defer d.devOpMu.Unlock()
	d.exposeOpMu.Lock()
	defer d.exposeOpMu.Unlock()
	if d.ctx.Err() != nil || d.exposeSup == nil || d.exposeSup.isClosed() {
		return
	}
	if _, active := d.exposeSup.ruleByName(normName); active {
		return
	}
	var updatedPrefs prefs.Prefs
	if perr := d.updatePrefs(func(p *prefs.Prefs) error {
		p.Expose, _ = prefs.RemoveExposeRule(p.Expose, normName)
		updatedPrefs = p.Clone()
		return nil
	}); perr != nil {
		fmt.Fprintf(d.exposeLog, "remove revoked rule %q from prefs failed: %v\n", normName, perr)
		return
	}
	fmt.Fprintf(d.exposeLog, "removed revoked rule %q from prefs.json\n", normName)

	if d.isNodeRunning() || d.isDeviceRunning() || d.exposeCount() > 0 || updatedPrefs.HasActiveSubsystems() {
		return
	}
	fmt.Fprintf(d.exposeLog, "no active subsystems remain after revoking %q; uninstalling service and shutting down\n", normName)
	if _, uerr := d.uninstallService(); uerr != nil {
		fmt.Fprintf(d.exposeLog, "uninstall service after revoke failed: %v\n", uerr)
	}
	d.upgradeMu.Lock()
	d.explicitShutdown = true
	d.pendingUpgradeBin = ""
	d.upgradeMu.Unlock()
	d.cancel()
}

type exposeAddReq struct {
	Name         string            `json:"name,omitempty"`
	Target       string            `json:"target"`
	PreserveHost bool              `json:"preserve_host,omitempty"`
	Auth         string            `json:"auth,omitempty"`
	WaitMs       int               `json:"wait_ms,omitempty"`
	PreBoot      bool              `json:"pre_boot,omitempty"`
	PreBootPrev  *prefs.ExposeRule `json:"pre_boot_prev,omitempty"`
}

type exposeRemoveReq struct {
	Name string `json:"name,omitempty"`
	All  bool   `json:"all,omitempty"`
}

type exposeRemoveResp struct {
	Removed int `json:"removed"`
	subsystemSummary
}

func (d *daemonSupervisor) handleExposeList(w http.ResponseWriter, r *http.Request) {
	if !requireUnixMethod(w, r, http.MethodGet, "expose lifecycle") {
		return
	}
	rules := d.exposeList()
	if rules == nil {
		rules = []exposeStatus{}
	}
	writeJSON(w, http.StatusOK, exposeListResp{Rules: rules})
}

// rollbackExposePref restores or removes an expose rule in prefs.json.
// Callers must hold d.exposeOpMu so lock ordering stays exposeOpMu -> prefsMu.
func (d *daemonSupervisor) rollbackExposePref(name string, hadPrev bool, prev prefs.ExposeRule) {
	_ = d.updatePrefs(func(p *prefs.Prefs) error {
		if hadPrev {
			updated, _, uerr := prefs.UpsertExposeRule(p.Expose, prev)
			if uerr != nil {
				return uerr
			}
			p.Expose = updated
			return nil
		}
		p.Expose, _ = prefs.RemoveExposeRule(p.Expose, name)
		return nil
	})
}

func (d *daemonSupervisor) handleExposeAdd(w http.ResponseWriter, r *http.Request) {
	if !requireUnixPost(w, r, "expose lifecycle") {
		return
	}
	if d.exposeSup == nil {
		writeJSONError(w, http.StatusConflict, "expose supervisor is unavailable")
		return
	}
	var req exposeAddReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON request body")
		return
	}
	rule, err := prefs.NormalizeExposeRule(prefs.ExposeRule{
		Name:         req.Name,
		Target:       req.Target,
		PreserveHost: req.PreserveHost,
		Auth:         req.Auth,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	d.exposeOpMu.Lock()
	if d.ctx.Err() != nil || d.exposeSup.isClosed() {
		d.exposeOpMu.Unlock()
		writeJSONError(w, http.StatusServiceUnavailable, "daemon is shutting down")
		return
	}
	prevWorkerRule, hadPrevWorker := d.exposeSup.ruleByName(rule.Name)
	wkr := d.exposeSup.Upsert(rule)
	if wkr == nil {
		d.exposeOpMu.Unlock()
		writeJSONError(w, http.StatusServiceUnavailable, "daemon is shutting down")
		return
	}
	if d.ctx.Err() != nil || d.exposeSup.isClosed() {
		d.exposeSup.Remove(rule.Name)
		d.exposeOpMu.Unlock()
		writeJSONError(w, http.StatusServiceUnavailable, "daemon is shutting down")
		return
	}
	var prevPrefRule prefs.ExposeRule
	var hadPrevPref bool
	persistErr := d.updatePrefs(func(p *prefs.Prefs) error {
		for _, existing := range p.Expose {
			if strings.EqualFold(existing.Name, rule.Name) {
				prevPrefRule = existing
				hadPrevPref = true
				break
			}
		}
		updated, _, uerr := prefs.UpsertExposeRule(p.Expose, rule)
		if uerr != nil {
			return uerr
		}
		p.Expose = updated
		return nil
	})
	if persistErr != nil {
		if hadPrevWorker {
			d.exposeSup.Upsert(prevWorkerRule)
		} else {
			d.exposeSup.Remove(rule.Name)
		}
		d.exposeOpMu.Unlock()
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("save prefs: %v", persistErr))
		return
	}
	if d.ctx.Err() != nil || d.exposeSup.isClosed() {
		d.rollbackExposePref(rule.Name, hadPrevPref, prevPrefRule)
		d.exposeSup.Remove(rule.Name)
		d.exposeOpMu.Unlock()
		writeJSONError(w, http.StatusServiceUnavailable, "daemon is shutting down")
		return
	}
	d.exposeOpMu.Unlock()

	rollbackHadPrev := hadPrevPref
	rollbackPrevPref := prevPrefRule
	rollbackHadWorker := hadPrevWorker
	rollbackPrevWorker := prevWorkerRule
	if req.PreBoot {
		if req.PreBootPrev != nil {
			rollbackHadPrev = true
			rollbackPrevPref = *req.PreBootPrev
			rollbackHadWorker = true
			rollbackPrevWorker = *req.PreBootPrev
		} else {
			rollbackHadPrev = false
			rollbackPrevPref = prefs.ExposeRule{}
			rollbackHadWorker = false
			rollbackPrevWorker = prefs.ExposeRule{}
		}
	}

	waitDur := 5 * time.Second
	if req.WaitMs < 0 {
		waitDur = 0
	} else if req.WaitMs > 0 {
		waitDur = time.Duration(req.WaitMs) * time.Millisecond
		if waitDur > 15*time.Second {
			waitDur = 15 * time.Second
		}
	}
	st := wkr.waitInitial(r.Context(), waitDur)
	if st.State == exposeStateError && isDeterministicExposeError(st.ErrorCode) {
		d.exposeOpMu.Lock()
		if d.ctx.Err() == nil && !d.exposeSup.isClosed() && d.exposeSup.isCurrentWorker(rule.Name, wkr) {
			d.rollbackExposePref(rule.Name, rollbackHadPrev, rollbackPrevPref)
			if rollbackHadWorker {
				d.exposeSup.Upsert(rollbackPrevWorker)
			} else {
				d.exposeSup.removeIfCurrent(rule.Name, wkr)
			}
		}
		d.exposeOpMu.Unlock()
	}
	writeJSON(w, http.StatusOK, st)
}

func (d *daemonSupervisor) handleExposeRemove(w http.ResponseWriter, r *http.Request) {
	if !requireUnixPost(w, r, "expose lifecycle") {
		return
	}
	if d.exposeSup == nil {
		writeJSONError(w, http.StatusConflict, "expose supervisor is unavailable")
		return
	}
	var req exposeRemoveReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON request body")
		return
	}

	var removed int
	if req.All {
		d.exposeOpMu.Lock()
		var had int
		persistErr := d.persistPrefs(func(p *prefs.Prefs) {
			had = len(p.Expose)
			p.Expose = nil
		})
		if persistErr != nil {
			d.exposeOpMu.Unlock()
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("save prefs: %v", persistErr))
			return
		}
		stopped := d.exposeSup.RemoveAll()
		d.exposeOpMu.Unlock()
		removed = max(had, stopped)
	} else {
		normName, err := prefs.NormalizeExposeName(req.Name)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		var removedPref bool
		d.exposeOpMu.Lock()
		persistErr := d.persistPrefs(func(p *prefs.Prefs) {
			p.Expose, removedPref = prefs.RemoveExposeRule(p.Expose, normName)
		})
		if persistErr != nil {
			d.exposeOpMu.Unlock()
			writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("save prefs: %v", persistErr))
			return
		}
		removedWorker := d.exposeSup.Remove(normName)
		d.exposeOpMu.Unlock()
		if removedPref || removedWorker {
			removed = 1
		}
	}

	writeJSON(w, http.StatusOK, exposeRemoveResp{
		Removed:          removed,
		subsystemSummary: d.subsystemSummary(),
	})
}

func (d *daemonSupervisor) handleExtStart(w http.ResponseWriter, r *http.Request) {
	if !requireUnixPost(w, r, "extension lifecycle") {
		return
	}
	if d.extSup == nil {
		writeJSONError(w, http.StatusConflict, "extension supervisor is unavailable")
		return
	}
	name := r.PathValue("name")
	if !ext.ValidName(name) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid extension name %q", name))
		return
	}
	if !d.isNodeRunning() {
		writeJSON(w, http.StatusOK, map[string]any{"name": name, "running": false})
		return
	}
	if err := d.extSup.Start(name); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, errDaemonShuttingDown) {
			code = http.StatusServiceUnavailable
		}
		writeJSONError(w, code, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": name, "running": true})
}

func (d *daemonSupervisor) handleExtStop(w http.ResponseWriter, r *http.Request) {
	if !requireUnixPost(w, r, "extension lifecycle") {
		return
	}
	if d.extSup == nil {
		writeJSONError(w, http.StatusConflict, "extension supervisor is unavailable")
		return
	}
	name := r.PathValue("name")
	if !ext.ValidName(name) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid extension name %q", name))
		return
	}
	d.extSup.Stop(name)
	writeJSON(w, http.StatusOK, map[string]any{"name": name, "running": false})
}

func (d *daemonSupervisor) handleExtRestart(w http.ResponseWriter, r *http.Request) {
	if !requireUnixPost(w, r, "extension lifecycle") {
		return
	}
	if d.extSup == nil {
		writeJSONError(w, http.StatusConflict, "extension supervisor is unavailable")
		return
	}
	name := r.PathValue("name")
	if !ext.ValidName(name) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("invalid extension name %q", name))
		return
	}
	if !d.isNodeRunning() {
		writeJSON(w, http.StatusOK, map[string]any{"name": name, "running": false})
		return
	}
	if err := d.extSup.Restart(name); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, errDaemonShuttingDown) {
			code = http.StatusServiceUnavailable
		}
		writeJSONError(w, code, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": name, "running": true})
}
