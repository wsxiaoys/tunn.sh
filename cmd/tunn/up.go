package main

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"tunn.sh/internal/dialcli"
	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/webproxy"
)

//go:embed ui/*
var uiFS embed.FS

// The caller-side `tunn up` / `tunn down` / `tunn _up` device runtime: one
// loopback http.Server hosting the embedded local UI, LocalAPI (/v1/status,
// /v1/web, /v1/logs), PAC endpoint (/proxy.pac), and the runtime-toggleable
// `*.tunn` HTTP/CONNECT proxy (internal/webproxy), alongside the persistent
// `_signal` Unix socket supervisor (internal/dialcli).
const (
	// upUnitName / upLaunchLabel name the installed user service. They are
	// distinct from the node daemon's (`tunn` / `sh.tunn.client`) so a machine
	// can be both a node and a desktop device.
	upUnitName    = "tunn-up"
	upLaunchLabel = "sh.tunn.up"

	// upDefaultRelay is the relay `_up` resolves node names against.
	upDefaultRelay = "tunn.sh"

	// upReadyTimeout bounds how long `tunn up` waits for the freshly started
	// service's LocalAPI to answer.
	upReadyTimeout = 5 * time.Second
	upReadyPoll    = 100 * time.Millisecond

	// upProbeTimeout bounds the liveness / status probe `tunn status` and the
	// ready wait use.
	upProbeTimeout = 500 * time.Millisecond

	// upShutdownWait bounds how long `_up` waits for the `_signal` supervisor
	// to unwind after its context is cancelled.
	upShutdownWait = 2 * time.Second

	// upLogRingCap is the number of recent log lines retained in memory for
	// `GET /v1/logs`.
	upLogRingCap      = 1000
	upDefaultLogLines = 200

	// Short-lived in-memory Host-rejection prompt bounds.
	rewritePromptTTL  = 5 * time.Minute
	maxRewritePrompts = 32
)

// upDaemonConfig configures `tunn _up` and `tunn up --foreground`.
type upDaemonConfig struct {
	Addr       string       // loopback listen address (127.0.0.1:<port>)
	ExitPort   int          // loopback port for the local mixed exit proxy (0 -> prefs EffectiveExitPort)
	Relay      string       // relay ssh host the node names resolve against
	Log        io.Writer    // additional log sink (e.g. stderr in -f mode)
	LogPath    string       // file path to tee logs to (default $TUNN_STATE/up.log)
	Foreground bool         // true when started via `tunn up -f`
	OnReady    func(string) // optional callback invoked with the bound host:port once listening
	OnShutdown func()       // optional callback invoked when http.Server.Shutdown starts
}

// upState is the runtime port-discovery file stored in $TUNN_STATE/up.json.
// Persistent browser-proxy settings live in $TUNN_DATA/prefs.json.
type upState struct {
	Port     int `json:"port"`
	ExitPort int `json:"exit_port,omitempty"`
}

// upPACStatePath is the file sysproxy records its changes in. The filename
// stays `web-pac.json` across the upgrade so a PAC applied before the upgrade
// is still restorable by `tunn down`.
func upPACStatePath() string { return filepath.Join(env.StateDir(), "web-pac.json") }

// upStatePath is the device runtime state file ($TUNN_STATE/up.json).
func upStatePath() string { return filepath.Join(env.StateDir(), "up.json") }

// upLogPath is the default device runtime log file ($TUNN_STATE/up.log).
func upLogPath() string { return filepath.Join(env.StateDir(), "up.log") }

func loadUpState(path string) (upState, bool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return upState{}, false, nil
		}
		return upState{}, false, err
	}
	var st upState
	if err := json.Unmarshal(b, &st); err != nil {
		return upState{}, false, err
	}
	return st, true, nil
}

func saveUpState(path string, st upState) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp, err := os.CreateTemp(dir, ".up-state-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}

// ── CLI entrypoints ─────────────────────────────────────────────────────────

// runUp implements `tunn up [--port 22879] [--exit-port 22880] [--relay <host[:port]>] [-f|--foreground] [--no-open]`.
func runUp(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("up", usageUp, stderr)
	port := fs.Int("port", upDefaultPort, "loopback port for the local panel and browser proxy")
	exitPortFlag := fs.Int("exit-port", prefs.DefaultExitPort, "loopback port for the local mixed exit proxy")
	relay := fs.String("relay", upDefaultRelay, "tunn.sh relay address (host or host:port)")
	var foreground bool
	fs.BoolVar(&foreground, "f", false, "run in the foreground without installing a user service")
	fs.BoolVar(&foreground, "foreground", false, "run in the foreground without installing a user service")
	noOpen := fs.Bool("no-open", false, "do not open the local panel in the browser")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: "+usageUp)
		return exitUsage
	}
	if *port < 1 || *port > 65535 {
		fmt.Fprintf(stderr, "tunn.sh: up: invalid --port %d\n", *port)
		return exitUsage
	}

	exitPortExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "exit-port" {
			exitPortExplicit = true
		}
	})

	var resolvedExitPort int
	if exitPortExplicit {
		if *exitPortFlag < 1 || *exitPortFlag > 65535 {
			fmt.Fprintf(stderr, "tunn.sh: up: invalid --exit-port %d\n", *exitPortFlag)
			return exitUsage
		}
		resolvedExitPort = *exitPortFlag
	} else {
		p, _ := prefs.Load(env.DataDir())
		resolvedExitPort = p.EffectiveExitPort()
	}
	if resolvedExitPort == *port {
		fmt.Fprintf(stderr, "tunn.sh: up: --exit-port %d must differ from --port %d\n", resolvedExitPort, *port)
		return exitUsage
	}
	if exitPortExplicit {
		if err := updateExitPortPref(resolvedExitPort); err != nil {
			fmt.Fprintf(stderr, "tunn.sh: up: save prefs.json failed: %v\n", err)
		}
	}

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(*port))
	exitAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(resolvedExitPort))

	if foreground {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		cfg := upDaemonConfig{
			Addr:       addr,
			ExitPort:   resolvedExitPort,
			Relay:      *relay,
			Log:        stderr,
			LogPath:    upLogPath(),
			Foreground: true,
			OnReady: func(bound string) {
				panelURL := "http://" + bound + "/"
				fmt.Fprintln(stdout, "✔ tunn up (foreground)")
				fmt.Fprintf(stdout, "  panel:   %s\n", panelURL)
				fmt.Fprintf(stdout, "  pac:     http://%s%s\n", bound, webproxy.PACPath)
				fmt.Fprintf(stdout, "  exit:    %s (%s)\n", exit.SOCKS5ProxyURL(exitAddr), exit.HTTPProxyURL(exitAddr))
				if !*noOpen && !upIsHeadless() {
					go func() { _ = upOpenBrowser(panelURL) }()
				}
			},
		}
		return serveUp(ctx, cfg, stderr)
	}

	exe, err := upExecutable()
	if err != nil || exe == "" {
		fmt.Fprintln(stderr, "tunn.sh: up: cannot resolve the tunn executable:", err)
		return exitErr
	}

	// Opportunistically remove any leftover pre-rename web service unit.
	if actions, rerr := removeLegacyWebService(); rerr == nil {
		for _, a := range actions {
			fmt.Fprintln(stderr, "tunn.sh: "+a)
		}
	}

	svcExitPort := 0
	if exitPortExplicit {
		svcExitPort = resolvedExitPort
	}
	path, mode, err := installUpService(exe, *port, svcExitPort, *relay, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: up:", err)
		return exitErr
	}
	if err := upWaitReady(addr, upReadyTimeout); err != nil {
		fmt.Fprintf(stderr, "tunn.sh: up: installed %s (%s) but http://%s/v1/status is not answering: %v\n",
			mode, path, addr, err)
		return exitErr
	}

	panelURL := "http://" + addr + "/"
	pacURL := "http://" + addr + webproxy.PACPath
	fmt.Fprintln(stdout, "✔ tunn up")
	fmt.Fprintf(stdout, "  panel:   %s\n", panelURL)
	fmt.Fprintf(stdout, "  pac:     %s\n", pacURL)
	fmt.Fprintf(stdout, "  exit:    %s (%s)\n", exit.SOCKS5ProxyURL(exitAddr), exit.HTTPProxyURL(exitAddr))
	fmt.Fprintf(stdout, "  service: %s (%s)\n", mode, path)

	if !*noOpen && !upIsHeadless() {
		_ = upOpenBrowser(panelURL)
	}
	return 0
}

// runDown implements `tunn down`: restores the system PAC tunn applied, stops
// and removes the user service, and returns to no-service mode. Idempotent.
func runDown(args []string, stderr io.Writer) int {
	fs := newFlagSet("down", usageDown, stderr)
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: "+usageDown)
		return exitUsage
	}
	restored, skipped, err := upRestorePAC(upPACStatePath())
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: down: system PAC:", err)
		return exitErr
	}
	for _, s := range restored {
		fmt.Fprintln(stderr, "tunn.sh: restored system PAC on "+s)
	}
	for _, s := range skipped {
		fmt.Fprintln(stderr, "tunn.sh: left "+s+" alone (changed since tunn applied it)")
	}
	actions, err := uninstallUpService()
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: down:", err)
		return exitErr
	}
	if legacyActions, lerr := removeLegacyWebService(); lerr == nil {
		actions = append(actions, legacyActions...)
	}
	stateRemoved := os.Remove(upStatePath()) == nil
	if len(actions) == 0 && len(restored) == 0 && len(skipped) == 0 && !stateRemoved {
		fmt.Fprintln(stderr, "tunn.sh: nothing installed or running; already down")
		return 0
	}
	for _, a := range actions {
		fmt.Fprintln(stderr, "tunn.sh: "+a)
	}
	fmt.Fprintln(stderr, "tunn.sh: tunn down")
	return 0
}

// runUpDaemon is the hidden `tunn _up` subcommand: the foreground device
// runtime the installed user service executes.
func runUpDaemon(args []string, stderr io.Writer) int {
	fs := newFlagSet("_up", usageUpInternal, stderr)
	port := fs.Int("port", upDefaultPort, "loopback port for the local panel and browser proxy")
	exitPortFlag := fs.Int("exit-port", 0, "loopback port for the local mixed exit proxy")
	relay := fs.String("relay", upDefaultRelay, "tunn.sh relay address (host or host:port)")
	logPath := fs.String("log", "", "append daemon logs to this file instead of the default state log")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: "+usageUpInternal)
		return exitUsage
	}
	if *port < 1 || *port > 65535 {
		fmt.Fprintf(stderr, "tunn.sh: _up: invalid --port %d\n", *port)
		return exitUsage
	}

	exitPortExplicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "exit-port" {
			exitPortExplicit = true
		}
	})
	if exitPortExplicit {
		if *exitPortFlag < 1 || *exitPortFlag > 65535 {
			fmt.Fprintf(stderr, "tunn.sh: _up: invalid --exit-port %d\n", *exitPortFlag)
			return exitUsage
		}
		if *exitPortFlag == *port {
			fmt.Fprintf(stderr, "tunn.sh: _up: --exit-port %d must differ from --port %d\n", *exitPortFlag, *port)
			return exitUsage
		}
		if err := updateExitPortPref(*exitPortFlag); err != nil {
			fmt.Fprintf(stderr, "tunn.sh: _up: save prefs.json failed: %v\n", err)
		}
	}

	targetLog := upLogPath()
	if *logPath != "" {
		targetLog = *logPath
		upDetachConsole()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg := upDaemonConfig{
		Addr:     net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)),
		ExitPort: *exitPortFlag,
		Relay:    *relay,
		LogPath:  targetLog,
	}
	return serveUp(ctx, cfg, stderr)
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
	ring := newLogRing(upLogRingCap)

	var logFile *os.File
	writers := []io.Writer{ring}
	if cfg.LogPath != "" {
		if err := os.MkdirAll(filepath.Dir(cfg.LogPath), 0o755); err != nil {
			fmt.Fprintf(stderr, "tunn.sh: _up: cannot create log directory: %v\n", err)
			return exitErr
		}
		f, err := os.OpenFile(cfg.LogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			fmt.Fprintf(stderr, "tunn.sh: _up: cannot open log file: %v\n", err)
			return exitErr
		}
		logFile = f
		defer logFile.Close()
		writers = append(writers, logFile)
	}
	if cfg.Log != nil {
		writers = append(writers, cfg.Log)
	}
	logWriter := &syncWriter{w: io.MultiWriter(writers...)}

	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		fmt.Fprintf(stderr, "tunn.sh: _up: listen %s: %v\n", cfg.Addr, err)
		fmt.Fprintf(logWriter, "tunn up: listen %s: %v\n", cfg.Addr, err)
		return exitErr
	}
	actualAddr := ln.Addr().String()
	actualPort := ln.Addr().(*net.TCPAddr).Port

	// Load persisted browser-proxy and exit-port preferences from prefs.json.
	initialPrefs, _ := prefs.Load(env.DataDir())
	initialWebEnabled := initialPrefs.Web.Enabled
	initialRewrite := initialPrefs.Web.Rewrite

	exitPort := cfg.ExitPort
	if exitPort <= 0 {
		exitPort = initialPrefs.EffectiveExitPort()
	}
	exitClient := exit.NewClient(exit.ClientConfig{
		Dial: upExitDial(cfg.Relay, logWriter),
		Log:  logWriter,
	})
	defer exitClient.Close()

	rt := &upRuntime{
		addr:       actualAddr,
		port:       actualPort,
		exitClient: exitClient,
		relay:      cfg.Relay,
		foreground: cfg.Foreground,
		logPath:    cfg.LogPath,
		ring:       ring,
		logw:       logWriter,
		webEnabled: initialWebEnabled,
		prompts:    make(map[string]rewritePrompt),
		shutdownCh: make(chan struct{}),
	}
	if rt.logPath == "" {
		rt.logPath = upLogPath()
	}

	localMux := rt.buildMux()
	secured := localSecurityMiddleware(actualPort, localMux)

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
	proxyHandler.SetEnabled(initialWebEnabled)
	rt.proxy = proxyHandler
	defer proxyHandler.Close()

	exitListenTarget := upExitListenAddr(exitPort)
	exitSrv, err := upNewExitServer(exit.MixedConfig{
		Addr:   exitListenTarget,
		Client: exitClient,
		DialTunn: func(ctx context.Context, node string, port uint16) (net.Conn, error) {
			return proxyHandler.DialNode(ctx, node, int(port))
		},
		Log: logWriter,
	})
	if err != nil {
		_ = ln.Close()
		fmt.Fprintf(stderr, "tunn.sh: _up: exit proxy %s: %v\n", exitListenTarget, err)
		fmt.Fprintf(logWriter, "tunn up: exit proxy %s: %v\n", exitListenTarget, err)
		return exitErr
	}
	exitLn, err := exitSrv.Listen()
	if err != nil {
		_ = ln.Close()
		fmt.Fprintf(stderr, "tunn.sh: _up: exit proxy listen %s: %v\n", exitListenTarget, err)
		fmt.Fprintf(logWriter, "tunn up: exit proxy listen %s: %v\n", exitListenTarget, err)
		return exitErr
	}
	actualExitAddr := exitLn.Addr().String()
	actualExitPort := exitLn.Addr().(*net.TCPAddr).Port
	rt.exitAddr = actualExitAddr
	rt.exitPort = actualExitPort

	_ = saveUpState(upStatePath(), upState{Port: actualPort, ExitPort: actualExitPort})

	if initialWebEnabled {
		rt.webMu.Lock()
		res, aerr := upApplyPAC(rt.pacURLLocked(), upPACStatePath())
		if aerr != nil {
			fmt.Fprintf(logWriter, "tunn up: system PAC apply failed: %v\n", aerr)
		} else {
			rt.pacResult = res
		}
		rt.webMu.Unlock()
	}

	httpSrv := &http.Server{
		Handler:           proxyHandler,
		ReadHeaderTimeout: 30 * time.Second,
		ErrorLog:          log.New(logWriter, "", 0),
	}
	if cfg.OnShutdown != nil {
		httpSrv.RegisterOnShutdown(cfg.OnShutdown)
	}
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
		sigErr <- upRunSignal(sigCtx, dialcli.SignalProxyConfig{Relay: cfg.Relay, Log: logWriter})
	}()

	exitCode := 0
	sigDone := false
	select {
	case <-ctx.Done():
	case err := <-srvErr:
		if err != nil {
			fmt.Fprintf(stderr, "tunn.sh: _up: http: %v\n", err)
			fmt.Fprintf(logWriter, "tunn up: http: %v\n", err)
			exitCode = exitErr
		}
	case err := <-exitErrCh:
		if err != nil {
			fmt.Fprintf(stderr, "tunn.sh: _up: exit proxy: %v\n", err)
			fmt.Fprintf(logWriter, "tunn up: exit proxy: %v\n", err)
			exitCode = exitErr
		}
	case err := <-sigErr:
		sigDone = true
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			fmt.Fprintf(stderr, "tunn.sh: _up: _signal: %v\n", err)
			fmt.Fprintf(logWriter, "tunn up: _signal: %v\n", err)
			exitCode = exitErr
		}
	}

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
		fmt.Fprintf(logWriter, "tunn up: restore system PAC failed: %v\n", rerr)
	} else if len(restored) > 0 {
		fmt.Fprintf(logWriter, "tunn up: restored system PAC on %s\n", strings.Join(restored, ", "))
	}
	rt.webMu.Unlock()
	return exitCode
}

// ── LocalAPI & embedded UI ──────────────────────────────────────────────────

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
	exitPort   int
	exitClient *exit.Client
	relay      string
	foreground bool
	logPath    string
	ring       *logRing
	logw       io.Writer
	proxy      *webproxy.Handler
	shutdownCh chan struct{}

	webMu          sync.Mutex
	webEnabled     bool
	pacResult      sysproxy.ApplyResult
	pacVersion     int
	pacExitApplied bool

	exitOpMu           sync.Mutex
	exitMu             sync.Mutex
	exitEnabled        bool
	exitNodes          []exitNodeInfo
	exitNodesErr       string
	exitNodesFetchedAt time.Time

	promptMu sync.Mutex
	prompts  map[string]rewritePrompt
}

func (rt *upRuntime) pacURLLocked() string {
	base := "http://" + rt.addr + webproxy.PACPath
	if rt.pacVersion > 0 {
		return fmt.Sprintf("%s?v=%d", base, rt.pacVersion)
	}
	return base
}

func (rt *upRuntime) pacURL() string {
	rt.webMu.Lock()
	defer rt.webMu.Unlock()
	return rt.pacURLLocked()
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

// ── browser opener ──────────────────────────────────────────────────────────

func isHeadlessEnv() bool {
	if os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" {
		return true
	}
	if upGOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return true
	}
	return false
}

func openBrowser(rawURL string) error {
	var cmd *exec.Cmd
	switch upGOOS {
	case "darwin":
		cmd = exec.Command("open", rawURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL)
	default:
		cmd = exec.Command("xdg-open", rawURL)
	}
	return cmd.Start()
}

// ── probing & status ────────────────────────────────────────────────────────

func waitUpReady(addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if upProbe(addr) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("device LocalAPI at %s did not come up", addr)
		}
		time.Sleep(upReadyPoll)
	}
}

func probeUp(addr string) bool {
	_, ok := fetchUpStatus(addr)
	return ok
}

func fetchUpStatus(addr string) ([]byte, bool) {
	client := http.Client{Timeout: upProbeTimeout}
	resp, err := client.Get("http://" + addr + "/v1/status")
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || len(body) == 0 {
		return nil, false
	}
	return body, true
}

func listenHostFromPAC(pacURL string) string {
	u, err := url.Parse(pacURL)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Host
}

// upListenAddr determines the loopback address where `tunn _up` is expected to
// listen, strictly read-only.
func upListenAddr() string {
	if st, ok, err := loadUpState(upStatePath()); err == nil && ok && st.Port > 0 {
		return net.JoinHostPort("127.0.0.1", strconv.Itoa(st.Port))
	}
	if pst, ok, err := upLoadPACState(upPACStatePath()); err == nil && ok {
		if a := listenHostFromPAC(pst.PACURL); a != "" {
			return a
		}
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(upDefaultPort))
}

type recentOriginStatus struct {
	Origin         string `json:"origin"`
	LastStatus     int    `json:"last_status"`
	RewriteEnabled bool   `json:"rewrite_enabled"`
}

// deviceStatus is the caller-side `tunn up` device section of statusReport,
// shared between `GET /v1/status` and `tunn status --json`.
type deviceStatus struct {
	Installed         bool                 `json:"installed"`
	Running           bool                 `json:"running"`
	Mode              string               `json:"mode"`
	UnitPath          string               `json:"unit_path,omitempty"`
	Listen            string               `json:"listen,omitempty"`
	PanelURL          string               `json:"panel_url,omitempty"`
	Relay             string               `json:"relay,omitempty"`
	LogPath           string               `json:"log_path"`
	WebEnabled        bool                 `json:"web_enabled"`
	Rewrite           map[string]bool      `json:"rewrite,omitempty"`
	RecentOrigins     []recentOriginStatus `json:"recent_origins,omitempty"`
	PAC               string               `json:"pac,omitempty"`
	PACState          string               `json:"pac_state"`
	Applied           []string             `json:"applied,omitempty"`
	Conflicts         []sysproxy.Conflict  `json:"conflicts,omitempty"`
	Unsupported       bool                 `json:"unsupported,omitempty"`
	UnsupportedReason string               `json:"unsupported_reason,omitempty"`
	Rules             string               `json:"rules,omitempty"`
	ExitPort          int                  `json:"exit_port,omitempty"`
	Exit              *exitStatus          `json:"exit,omitempty"`
}

// localDeviceStatus builds the read-only deviceStatus when `tunn _up` is not
// answering on the loopback listener.
func localDeviceStatus() deviceStatus {
	installed, mode, unitPath := detectInstalledUpService()
	listen := upListenAddr()
	ds := deviceStatus{
		Installed: installed,
		Running:   false,
		Mode:      mode,
		UnitPath:  unitPath,
		Listen:    listen,
		PanelURL:  "http://" + listen + "/",
		LogPath:   upLogPath(),
		PAC:       "http://" + listen + webproxy.PACPath,
		PACState:  "off",
	}
	exitPort := prefs.DefaultExitPort
	if p, err := prefs.Load(env.DataDir()); err == nil {
		ds.WebEnabled = p.Web.Enabled
		ds.Rewrite = p.Web.Rewrite
		exitPort = p.EffectiveExitPort()
	}
	if st, ok, err := loadUpState(upStatePath()); err == nil && ok && st.ExitPort > 0 {
		exitPort = st.ExitPort
	}
	exitAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(exitPort))
	ds.ExitPort = exitPort
	ds.Exit = &exitStatus{
		Status:    string(exit.StatusIdle),
		Listen:    exitAddr,
		SOCKS5URL: exit.SOCKS5ProxyURL(exitAddr),
		HTTPURL:   exit.HTTPProxyURL(exitAddr),
	}
	if pst, ok, err := upLoadPACState(upPACStatePath()); err == nil && ok {
		ds.PACState = "active"
		ds.PAC = pst.PACURL
	}
	return ds
}

// writeDeviceStatus prints the human-readable device summary in `tunn status`.
func writeDeviceStatus(w io.Writer, ds deviceStatus) {
	webWord := "off"
	if ds.WebEnabled {
		webWord = "on"
	}
	switch {
	case ds.Running:
		fmt.Fprintf(w, "device:  running (%s) · web %s · PAC %s\n", ds.Listen, webWord, ds.PACState)
		if ds.PanelURL != "" {
			fmt.Fprintf(w, "  panel: %s\n", ds.PanelURL)
		}
	case ds.Installed:
		fmt.Fprintf(w, "device:  installed, stopped (%s) · PAC %s\n", ds.Listen, ds.PACState)
	default:
		fmt.Fprintln(w, "device:  not installed")
	}
	if ds.LogPath != "" {
		fmt.Fprintf(w, "  log:   %s\n", ds.LogPath)
	}
}
