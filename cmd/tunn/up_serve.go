package main

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/webproxy"
)

//go:embed all:webui/dist
var uiFS embed.FS

// upDaemonConfig configures `tunn _up` and `tunn up --foreground`.
type upDaemonConfig struct {
	Addr       string       // loopback listen address (127.0.0.1:<port>)
	Relay      string       // relay ssh host the node names resolve against
	Log        io.Writer    // additional log sink (e.g. stderr in -f mode)
	LogPath    string       // file path to tee logs to (default $TUNN_STATE/up.log)
	Foreground bool         // true when started via `tunn up -f`
	OnReady    func(string) // optional callback invoked with the bound host:port once listening
	OnShutdown func()       // optional callback invoked when http.Server.Shutdown starts
}

// ── device runtime ──────────────────────────────────────────────────────────

// serveUp runs the `tunn _up` device runtime: one loopback http.Server
// mounting webproxy.NewHandler over the UI/LocalAPI mux, plus the persistent
// `_signal` supervisor. On context cancellation (SIGINT/SIGTERM), it tears
// down the server and `_signal` socket and restores the system PAC.
func serveUp(ctx context.Context, cfg upDaemonConfig, stderr io.Writer) int {
	if stderr == nil {
		stderr = io.Discard
	}

	ring, logWriter, closeLog, ok := setupUpLogging(cfg, stderr)
	if !ok {
		return exitErr
	}
	defer closeLog()

	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		fmt.Fprintf(stderr, "tunn.sh: _up: listen %s: %v\n", cfg.Addr, err)
		fmt.Fprintf(logWriter, "tunn up: listen %s: %v\n", cfg.Addr, err)
		return exitErr
	}
	actualAddr := ln.Addr().String()
	actualPort := ln.Addr().(*net.TCPAddr).Port

	// Load persisted browser-proxy preferences from prefs.json.
	initialPrefs, _ := prefs.Load(env.DataDir())
	initialWebEnabled := initialPrefs.Web.Enabled
	initialRewrite := initialPrefs.Web.Rewrite

	var exitSrvPtr atomic.Pointer[exit.MixedServer]
	onBypassIP := func(ip netip.Addr) {
		if srv := exitSrvPtr.Load(); srv != nil {
			srv.AddBypassIP(ip)
		}
	}

	exitPort := upExitPort(actualPort)
	exitCfg := exit.ClientConfig{
		Dial: upExitDial(cfg.Relay, logWriter),
		Log:  logWriter,
	}
	if reflect.ValueOf(upExitDial).Pointer() == reflect.ValueOf(defaultUpExitDial).Pointer() {
		exitCfg.Dial = newUpExitDial(cfg.Relay, logWriter, upExitDegraded, upExitDegradedRelays, false, false, onBypassIP)
		exitCfg.PeerRelayDial = newUpExitDial(cfg.Relay, logWriter, nil, upExitDegradedRelays, false, true, onBypassIP)
		exitCfg.DirectDial = newUpExitDial(cfg.Relay, logWriter, upExitDegraded, nil, true, false, onBypassIP)
		exitCfg.OnReset = func() {
			upExitDegraded.Clear()
			upExitDegradedRelays.Clear()
		}
		exitCfg.OnPeerRelayDegraded = func(node exit.ExitNode, relayName string) {
			upExitDegradedRelays.Mark(node.Name, relayName)
		}
	}
	exitClient := exit.NewClient(exitCfg)
	defer exitClient.Close()

	rt := newUpRuntime(actualAddr, actualPort, exitClient, cfg, ring, logWriter, initialWebEnabled)
	secured := localSecurityMiddleware(actualPort, rt.buildMux())

	proxyHandler, err := upNewProxyHandler(webproxy.Config{
		Addr:           actualAddr,
		Log:            logWriter,
		RewriteRules:   initialRewrite,
		OnHostRejected: rt.recordRewritePrompt,
	}, secured)
	if err != nil {
		_ = ln.Close()
		fmt.Fprintf(stderr, "tunn.sh: _up: proxy handler: %v\n", err)
		return exitErr
	}
	// Keep *.tunn forwarding always enabled on the unified local proxy (22880);
	// webEnabled purely controls *.tunn Web OS PAC installation.
	proxyHandler.SetEnabled(true)
	rt.proxy = proxyHandler
	defer proxyHandler.Close()

	exitSrv, exitLn, err := setupUpExitServer(exitPort, exitClient, proxyHandler, logWriter, stderr)
	if err != nil {
		_ = ln.Close()
		return exitErr
	}
	exitSrvPtr.Store(exitSrv)
	rt.exitSrv = exitSrv
	actualExitAddr := exitLn.Addr().String()
	rt.exitAddr = actualExitAddr
	proxyHandler.SetPACProxyAddr(actualExitAddr)

	restoreExcludeProxy := excludeUpSelfProxy(actualExitAddr)
	defer restoreExcludeProxy()

	_ = saveUpState(upStatePath(), upState{Port: actualPort})
	if initialWebEnabled {
		rt.applyInitialPAC()
	}

	httpSrv := newUpPanelServer(proxyHandler, secured, logWriter, cfg.OnShutdown)
	srvErr := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			srvErr <- err
		}
		close(srvErr)
	}()

	exitErrCh := make(chan error, 1)
	go func() {
		if err := exitSrv.Serve(exitLn); err != nil {
			exitErrCh <- err
		}
		close(exitErrCh)
	}()

	fmt.Fprintf(logWriter, "tunn up: listening on http://%s (pac %s, exit %s, web=%v, relay=%s)\n",
		actualAddr, rt.pacURL(), actualExitAddr, initialWebEnabled, cfg.Relay)

	if cfg.OnReady != nil {
		cfg.OnReady(actualAddr)
	}

	sigCtx, sigCancel := context.WithCancel(ctx)
	defer sigCancel()
	sigErr := make(chan error, 1)
	go func() {
		sigErr <- upRunSignal(sigCtx, cli.SignalProxyConfig{
			Relay: cfg.Relay,
			SSH:   strings.Fields(os.Getenv("TUNN_SSH")),
			Log:   logWriter,
		})
	}()

	exitCode, sigDone := waitUpTermination(ctx, srvErr, exitErrCh, sigErr, stderr, logWriter)
	shutdownUp(rt, httpSrv, exitSrv, exitClient, proxyHandler, sigCancel, sigErr, sigDone)
	return exitCode
}

func setupUpLogging(cfg upDaemonConfig, stderr io.Writer) (*logRing, io.Writer, func(), bool) {
	ring := newLogRing(upLogRingCap)
	writers := []io.Writer{ring}
	var logFile io.Closer
	if cfg.LogPath != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.LogPath), 0o755); err != nil {
			fmt.Fprintf(stderr, "tunn.sh: _up: cannot create log directory: %v\n", err)
			return nil, nil, nil, false
		}
		f, err := node.OpenRotatingLog(cfg.LogPath, node.DefaultMaxLogBytes)
		if err != nil {
			fmt.Fprintf(stderr, "tunn.sh: _up: cannot open log file: %v\n", err)
			return nil, nil, nil, false
		}
		logFile = f
		writers = append(writers, f)
	}
	if cfg.Log != nil {
		writers = append(writers, cfg.Log)
	}
	closeLog := func() {
		if logFile != nil {
			_ = logFile.Close()
		}
	}
	return ring, &syncWriter{w: io.MultiWriter(writers...)}, closeLog, true
}

// excludeUpSelfProxy excludes tunn up's own MixedServer listen address from
// ssh443 HTTP_PROXY/HTTPS_PROXY selection — both in-process and in child
// ssh / `tunn _ssh443` / `tunn dial` processes via ssh443.ExcludeProxyEnv —
// so tunn up cannot self-proxy-loop when HTTP_PROXY/HTTPS_PROXY points at
// its own listener.
func excludeUpSelfProxy(addr string) func() {
	unreg := ssh443.ExcludeProxyAddr(addr)
	prev, hadPrev := os.LookupEnv(ssh443.ExcludeProxyEnv)
	trimmed := strings.TrimSpace(addr)
	if trimmed != "" {
		if strings.TrimSpace(prev) == "" {
			_ = os.Setenv(ssh443.ExcludeProxyEnv, trimmed)
		} else {
			_ = os.Setenv(ssh443.ExcludeProxyEnv, prev+","+trimmed)
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			unreg()
			if hadPrev {
				_ = os.Setenv(ssh443.ExcludeProxyEnv, prev)
			} else {
				_ = os.Unsetenv(ssh443.ExcludeProxyEnv)
			}
		})
	}
}

func setupUpExitServer(
	exitPort int,
	exitClient *exit.Client,
	proxyHandler *webproxy.Handler,
	logWriter, stderr io.Writer,
) (*exit.MixedServer, net.Listener, error) {
	exitListenTarget := upExitListenAddr(exitPort)
	exitSrv, err := upNewExitServer(exit.MixedConfig{
		Addr:   exitListenTarget,
		Client: exitClient,
		DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
			return proxyHandler.DialNode(ctx, node, int(port))
		},
		TunnHTTPHandler: proxyHandler,
		ShouldRewriteTunn: func(host string, port uint16) bool {
			return proxyHandler.ShouldRewriteHost(host, int(port))
		},
		DirectHosts: upExitDirectHosts(),
		Log:         logWriter,
	})
	if err != nil {
		fmt.Fprintf(stderr, "tunn.sh: _up: exit proxy %s: %v\n", exitListenTarget, err)
		fmt.Fprintf(logWriter, "tunn up: exit proxy %s: %v\n", exitListenTarget, err)
		return nil, nil, err
	}
	exitLn, err := exitSrv.Listen()
	if err != nil {
		_ = exitSrv.Close()
		fmt.Fprintf(stderr, "tunn.sh: _up: exit proxy listen %s: %v\n", exitListenTarget, err)
		fmt.Fprintf(logWriter, "tunn up: exit proxy listen %s: %v\n", exitListenTarget, err)
		return nil, nil, err
	}
	return exitSrv, exitLn, nil
}

// newUpPanelServer wires the panel loopback HTTP server. Port 22879 serves ONLY
// the web panel UI (/), LocalAPI (/v1/*), and /proxy.pac; all proxy traffic
// goes through the unified local proxy on exitAddr (22880).
func newUpPanelServer(proxyHandler *webproxy.Handler, secured http.Handler, logWriter io.Writer, onShutdown func()) *http.Server {
	panelHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect && !r.URL.IsAbs() && r.URL.Host == "" && r.URL.Path == webproxy.PACPath {
			proxyHandler.ServeHTTP(w, r)
			return
		}
		secured.ServeHTTP(w, r)
	})
	httpSrv := &http.Server{
		Handler:           panelHandler,
		ReadHeaderTimeout: 30 * time.Second,
		ErrorLog:          log.New(logWriter, "", 0),
	}
	if onShutdown != nil {
		httpSrv.RegisterOnShutdown(onShutdown)
	}
	return httpSrv
}

func waitUpTermination(
	ctx context.Context,
	srvErr, exitErrCh, sigErr <-chan error,
	stderr, logWriter io.Writer,
) (exitCode int, sigDone bool) {
	select {
	case <-ctx.Done():
		return 0, false
	case err := <-srvErr:
		if err != nil {
			fmt.Fprintf(stderr, "tunn.sh: _up: http: %v\n", err)
			fmt.Fprintf(logWriter, "tunn up: http: %v\n", err)
			return exitErr, false
		}
		return 0, false
	case err := <-exitErrCh:
		if err != nil {
			fmt.Fprintf(stderr, "tunn.sh: _up: exit proxy: %v\n", err)
			fmt.Fprintf(logWriter, "tunn up: exit proxy: %v\n", err)
			return exitErr, false
		}
		return 0, false
	case err := <-sigErr:
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			fmt.Fprintf(stderr, "tunn.sh: _up: _signal: %v\n", err)
			fmt.Fprintf(logWriter, "tunn up: _signal: %v\n", err)
			return exitErr, true
		}
		return 0, true
	}
}

func shutdownUp(
	rt *upRuntime,
	httpSrv *http.Server,
	exitSrv *exit.MixedServer,
	exitClient *exit.Client,
	proxyHandler *webproxy.Handler,
	sigCancel context.CancelFunc,
	sigErr <-chan error,
	sigDone bool,
) {
	close(rt.shutdownCh)
	sigCancel()

	exitCloseDone := make(chan struct{})
	go func() {
		defer close(exitCloseDone)
		_ = exitSrv.Close()
		_ = exitClient.Close()
	}()

	shutCtx, shutCancel := context.WithTimeout(context.Background(), upShutdownWait)
	if err := httpSrv.Shutdown(shutCtx); err != nil {
		_ = httpSrv.Close()
	}
	shutCancel()
	select {
	case <-exitCloseDone:
	case <-time.After(upShutdownWait):
	}
	if !sigDone {
		select {
		case <-sigErr:
		case <-time.After(upShutdownWait):
		}
	}
	_ = proxyHandler.Close()

	// Always restore any system PAC tunn applied on shutdown (SIGINT/SIGTERM).
	rt.webMu.Lock()
	if restored, _, rerr := upRestorePAC(upPACStatePath()); rerr != nil {
		fmt.Fprintf(rt.logw, "tunn up: restore system PAC failed: %v\n", rerr)
	} else if len(restored) > 0 {
		fmt.Fprintf(rt.logw, "tunn up: restored system PAC on %s\n", strings.Join(restored, ", "))
	}
	rt.webMu.Unlock()
}

// ── LocalAPI & embedded UI runtime state ────────────────────────────────────

type rewritePrompt struct {
	ID        string `json:"id"`
	Origin    string `json:"origin"`
	URL       string `json:"url"`
	Status    int    `json:"status"`
	Snippet   string `json:"snippet,omitempty"`
	createdAt time.Time
}

type upRuntime struct {
	addr       string
	port       int
	exitAddr   string
	exitClient *exit.Client
	exitSrv    *exit.MixedServer
	relay      string
	foreground bool
	logPath    string
	ring       *logRing
	logw       io.Writer
	proxy      *webproxy.Handler
	shutdownCh chan struct{}

	webMu      sync.Mutex
	webEnabled bool
	pacResult  sysproxy.ApplyResult

	exitOpMu           sync.Mutex
	exitMu             sync.Mutex
	exitEnabled        bool
	exitNodes          []exitNodeInfo
	exitNodesErr       string
	exitNodesFetchedAt time.Time
	exitNodesInFlight  *exitNodesFetchCall

	promptMu sync.Mutex
	prompts  map[string]rewritePrompt

	pingMu       sync.Mutex
	pingResults  map[string]ping.PingResult
	pingInFlight map[string]*pingCall
}

func newUpRuntime(
	addr string,
	port int,
	exitClient *exit.Client,
	cfg upDaemonConfig,
	ring *logRing,
	logw io.Writer,
	webEnabled bool,
) *upRuntime {
	rt := &upRuntime{
		addr:         addr,
		port:         port,
		exitClient:   exitClient,
		relay:        cfg.Relay,
		foreground:   cfg.Foreground,
		logPath:      cfg.LogPath,
		ring:         ring,
		logw:         logw,
		webEnabled:   webEnabled,
		prompts:      make(map[string]rewritePrompt),
		pingResults:  make(map[string]ping.PingResult),
		pingInFlight: make(map[string]*pingCall),
		shutdownCh:   make(chan struct{}),
	}
	if rt.logPath == "" {
		rt.logPath = upLogPath()
	}
	return rt
}

func (rt *upRuntime) applyInitialPAC() {
	rt.webMu.Lock()
	res, aerr := upApplyPAC(rt.pacURL(), upPACStatePath())
	if aerr != nil {
		fmt.Fprintf(rt.logw, "tunn up: tunn web PAC apply failed: %v\n", aerr)
	} else {
		rt.pacResult = res
	}
	rt.webMu.Unlock()
}

func (rt *upRuntime) pacURL() string {
	return "http://" + rt.addr + webproxy.PACPath
}

func (rt *upRuntime) panelURL() string {
	return "http://" + rt.addr + "/"
}

func validTunnHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(u.Scheme, "http") || u.User != nil || u.Host == "" {
		return false
	}
	return httprewrite.NormalizeOrigin(u.Host) != ""
}

func (rt *upRuntime) recordRewritePrompt(hr webproxy.HostRejection) string {
	normOrigin := httprewrite.NormalizeOrigin(hr.Origin)
	if normOrigin == "" || !validTunnHTTPURL(hr.URL) {
		return ""
	}
	var rawID [16]byte
	if _, err := rand.Read(rawID[:]); err != nil {
		return ""
	}
	id := hex.EncodeToString(rawID[:])
	now := time.Now()

	rt.promptMu.Lock()
	defer rt.promptMu.Unlock()
	if rt.prompts == nil {
		rt.prompts = make(map[string]rewritePrompt)
	}
	// Prune expired entries.
	for k, p := range rt.prompts {
		if now.Sub(p.createdAt) > rewritePromptTTL {
			delete(rt.prompts, k)
		}
	}
	// Evict oldest if at capacity.
	for len(rt.prompts) >= maxRewritePrompts {
		var oldestKey string
		var oldestTime time.Time
		for k, p := range rt.prompts {
			if oldestKey == "" || p.createdAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = p.createdAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(rt.prompts, oldestKey)
	}
	rt.prompts[id] = rewritePrompt{
		ID:        id,
		Origin:    normOrigin,
		URL:       hr.URL,
		Status:    hr.Status,
		Snippet:   hr.Snippet,
		createdAt: now,
	}
	return rt.panelURL() + "?rewrite_prompt=" + id
}
