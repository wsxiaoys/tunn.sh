package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"tunn.sh/internal/dialcli"
	"tunn.sh/internal/env"
	"tunn.sh/internal/httprewrite"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/usersvc"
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

// upDefaultPort is the loopback port the device runtime listens on by default.
var upDefaultPort = webproxy.DefaultPort

// Test seams. Real installs use the defaults.
var (
	upGOOS       = runtime.GOOS
	upUserHome   = os.UserHomeDir
	upExecutable = os.Executable

	// upRunService runs a service-manager verb to completion and returns its
	// combined output.
	upRunService = func(name string, args ...string) ([]byte, error) {
		return exec.Command(name, args...).CombinedOutput()
	}

	upSystemdReachable  = func() bool { return usersvc.SystemdReachable(upRunService) }
	upLaunchdReachable  = func() bool { return usersvc.LaunchdReachable(upRunService) }
	upSchtasksReachable = func() bool { return usersvc.SchtasksReachable(upRunService) }
	upCurrentUserID     = currentUserID
	upDetachConsole     = detachUpConsole

	// upApplyPAC / upRestorePAC / upLoadPACState wrap internal/sysproxy so a
	// test never touches the host's network configuration.
	upApplyPAC     = sysproxy.ApplyPAC
	upRestorePAC   = sysproxy.RestorePAC
	upLoadPACState = sysproxy.LoadState

	// upProbe reports whether addr answers GET /v1/status with 200.
	upProbe = probeUp

	// upWaitReady polls addr until upProbe succeeds or timeout elapses.
	upWaitReady = waitUpReady

	// upFetchStatus fetches the raw GET /v1/status JSON body from addr.
	upFetchStatus = fetchUpStatus

	// upNewProxyHandler wraps webproxy.NewHandler so tests can substitute a
	// custom handler if needed.
	upNewProxyHandler = webproxy.NewHandler

	// upRunSignal is the `_signal` supervisor the device runtime hosts.
	upRunSignal = dialcli.RunSignalProxyPersistent

	// upOpenBrowser opens the local panel URL in the user's default browser.
	upOpenBrowser = openBrowser

	// upIsHeadless reports whether the current environment has no desktop GUI.
	upIsHeadless = isHeadlessEnv
)

// upDaemonConfig configures `tunn _up` and `tunn up --foreground`.
type upDaemonConfig struct {
	Addr       string       // loopback listen address (127.0.0.1:<port>)
	Relay      string       // relay ssh host the node names resolve against
	Log        io.Writer    // additional log sink (e.g. stderr in -f mode)
	LogPath    string       // file path to tee logs to (default $TUNN_STATE/up.log)
	Foreground bool         // true when started via `tunn up -f`
	OnReady    func(string) // optional callback invoked with the bound host:port once listening
}

// upState is the runtime port-discovery file stored in $TUNN_STATE/up.json.
// Persistent browser-proxy settings live in $TUNN_DATA/prefs.json.
type upState struct {
	Port int `json:"port"`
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

// runUp implements `tunn up [--port 22879] [--relay <host[:port]>] [-f|--foreground] [--no-open]`.
func runUp(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("up", usageUp, stderr)
	port := fs.Int("port", upDefaultPort, "loopback port for the local panel and browser proxy")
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

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(*port))

	if foreground {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		cfg := upDaemonConfig{
			Addr:       addr,
			Relay:      *relay,
			Log:        stderr,
			LogPath:    upLogPath(),
			Foreground: true,
			OnReady: func(bound string) {
				panelURL := "http://" + bound + "/"
				fmt.Fprintln(stdout, "✔ tunn up (foreground)")
				fmt.Fprintf(stdout, "  panel:   %s\n", panelURL)
				fmt.Fprintf(stdout, "  pac:     http://%s%s\n", bound, webproxy.PACPath)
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

	path, mode, err := installUpService(exe, *port, *relay, stderr)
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

	targetLog := upLogPath()
	if *logPath != "" {
		targetLog = *logPath
		upDetachConsole()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg := upDaemonConfig{
		Addr:    net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)),
		Relay:   *relay,
		LogPath: targetLog,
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

	// Load persisted browser-proxy preferences from prefs.json.
	initialPrefs, _ := prefs.Load(env.DataDir())
	initialWebEnabled := initialPrefs.Web.Enabled
	initialRewrite := initialPrefs.Web.Rewrite
	_ = saveUpState(upStatePath(), upState{Port: actualPort})

	rt := &upRuntime{
		addr:       actualAddr,
		port:       actualPort,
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

	if initialWebEnabled {
		rt.webMu.Lock()
		res, aerr := upApplyPAC(rt.pacURL(), upPACStatePath())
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
	srvErr := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			srvErr <- err
		}
		close(srvErr)
	}()

	fmt.Fprintf(logWriter, "tunn up: listening on http://%s (pac %s, web=%v, relay=%s)\n",
		actualAddr, rt.pacURL(), initialWebEnabled, cfg.Relay)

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
	shutCtx, shutCancel := context.WithTimeout(context.Background(), upShutdownWait)
	if err := httpSrv.Shutdown(shutCtx); err != nil {
		_ = httpSrv.Close()
	}
	shutCancel()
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

	promptMu sync.Mutex
	prompts  map[string]rewritePrompt
}

func (rt *upRuntime) pacURL() string {
	return "http://" + rt.addr + webproxy.PACPath
}

func (rt *upRuntime) panelURL() string {
	return "http://" + rt.addr + "/"
}

func (rt *upRuntime) buildMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/status", rt.handleStatus)
	mux.HandleFunc("/v1/web", rt.handleWeb)
	mux.HandleFunc("/v1/web/rewrite", rt.handleWebRewrite)
	mux.HandleFunc("/v1/web/rewrite-prompt", rt.handleWebRewritePrompt)
	mux.HandleFunc("/v1/logs", rt.handleLogs)

	sub, err := fs.Sub(uiFS, "ui")
	if err != nil {
		panic(err)
	}
	fileSrv := http.FileServer(http.FS(sub))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		fileSrv.ServeHTTP(w, r)
	})
	return mux
}

// localSecurityMiddleware enforces:
//   - 403 for any request whose Host is not 127.0.0.1:<port> or localhost:<port>
//   - 403 for a mutating POST /v1/* without same-origin evidence
//     (Sec-Fetch-Site: same-origin, matching Origin, or a non-browser client
//     sending neither Origin nor Sec-Fetch-Site).
func localSecurityMiddleware(port int, next http.Handler) http.Handler {
	portStr := strconv.Itoa(port)
	allowedHost1 := "127.0.0.1:" + portStr
	allowedHost2 := "localhost:" + portStr
	allowedOrigin1 := "http://" + allowedHost1
	allowedOrigin2 := "http://" + allowedHost2

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(strings.TrimSpace(r.Host))
		if host != allowedHost1 && host != allowedHost2 {
			http.Error(w, "forbidden: invalid Host header", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/") {
			sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")))
			origin := strings.ToLower(strings.TrimSpace(r.Header.Get("Origin")))
			if sfs != "" && sfs != "same-origin" {
				http.Error(w, "forbidden: cross-site request", http.StatusForbidden)
				return
			}
			if origin != "" && origin != allowedOrigin1 && origin != allowedOrigin2 {
				http.Error(w, "forbidden: cross-origin request", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (rt *upRuntime) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rep := buildStatusReport(rt.deviceStatus())
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(&rep)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

type webToggleReq struct {
	Enabled *bool `json:"enabled"`
}

type webToggleResp struct {
	Enabled           bool                `json:"enabled"`
	PACURL            string              `json:"pac_url"`
	PACState          string              `json:"pac_state"`
	Applied           []string            `json:"applied,omitempty"`
	Conflicts         []sysproxy.Conflict `json:"conflicts,omitempty"`
	Unsupported       bool                `json:"unsupported,omitempty"`
	UnsupportedReason string              `json:"unsupported_reason,omitempty"`
	Rules             string              `json:"rules,omitempty"`
	Restored          []string            `json:"restored,omitempty"`
	Skipped           []string            `json:"skipped,omitempty"`
}

func (rt *upRuntime) handleWeb(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req webToggleReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil || req.Enabled == nil {
		writeJSONError(w, http.StatusBadRequest, "expected JSON body {\"enabled\":true|false}")
		return
	}

	rt.webMu.Lock()
	defer rt.webMu.Unlock()

	select {
	case <-rt.shutdownCh:
		writeJSONError(w, http.StatusServiceUnavailable, "shutting down")
		return
	default:
	}

	want := *req.Enabled
	resp := webToggleResp{
		Enabled: want,
		PACURL:  rt.pacURL(),
	}

	if want {
		res, err := upApplyPAC(rt.pacURL(), upPACStatePath())
		if err != nil {
			fmt.Fprintf(rt.logw, "tunn up: web on: system PAC error: %v\n", err)
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		rt.proxy.SetEnabled(true)
		rt.webEnabled = true
		rt.pacResult = res
		if err := updateWebEnabledPref(true); err != nil {
			fmt.Fprintf(rt.logw, "tunn up: save prefs.json failed: %v\n", err)
		}
		resp.Applied = res.Applied
		resp.Conflicts = res.Conflicts
		resp.Unsupported = res.Unsupported
		resp.UnsupportedReason = res.UnsupportedReason
		switch {
		case res.Unsupported:
			resp.PACState = "unsupported"
			resp.Rules = sysproxy.FormatRules("127.0.0.1", rt.port)
		case len(res.Conflicts) > 0:
			resp.PACState = "conflict"
			resp.Rules = sysproxy.FormatRules("127.0.0.1", rt.port)
		default:
			resp.PACState = "active"
		}
		fmt.Fprintf(rt.logw, "tunn up: web proxy enabled (pac=%s)\n", resp.PACState)
	} else {
		restored, skipped, err := upRestorePAC(upPACStatePath())
		if err != nil {
			fmt.Fprintf(rt.logw, "tunn up: web off: system PAC restore error: %v\n", err)
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		rt.proxy.SetEnabled(false)
		rt.webEnabled = false
		rt.pacResult = sysproxy.ApplyResult{}
		if err := updateWebEnabledPref(false); err != nil {
			fmt.Fprintf(rt.logw, "tunn up: save prefs.json failed: %v\n", err)
		}
		resp.PACState = "off"
		resp.Restored = restored
		resp.Skipped = skipped
		fmt.Fprintf(rt.logw, "tunn up: web proxy disabled\n")
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(&resp)
}

func updateWebEnabledPref(enabled bool) error {
	dataDir := env.DataDir()
	p, err := prefs.Load(dataDir)
	if err != nil {
		return err
	}
	p.Web.Enabled = enabled
	return prefs.Save(dataDir, p)
}

type webRewriteReq struct {
	Default *bool  `json:"default,omitempty"`
	Origin  string `json:"origin,omitempty"`
	Enabled *bool  `json:"enabled,omitempty"`
	Remove  bool   `json:"remove,omitempty"`
}

type webRewriteResp struct {
	Rewrite map[string]bool `json:"rewrite"`
}

func (rt *upRuntime) handleWebRewrite(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req webRewriteReq
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if req.Default == nil && strings.TrimSpace(req.Origin) == "" {
		writeJSONError(w, http.StatusBadRequest, "expected \"default\" and/or \"origin\"")
		return
	}
	var normOrigin string
	if strings.TrimSpace(req.Origin) != "" {
		normOrigin = httprewrite.NormalizeOrigin(req.Origin)
		if normOrigin == "" {
			writeJSONError(w, http.StatusBadRequest, "invalid origin: expected <node>.tunn[:port]")
			return
		}
		if !req.Remove && req.Enabled == nil {
			writeJSONError(w, http.StatusBadRequest, "expected \"enabled\" or \"remove\" for origin")
			return
		}
	}

	rt.webMu.Lock()
	defer rt.webMu.Unlock()

	select {
	case <-rt.shutdownCh:
		writeJSONError(w, http.StatusServiceUnavailable, "shutting down")
		return
	default:
	}

	dataDir := env.DataDir()
	p, err := prefs.Load(dataDir)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("load prefs: %v", err))
		return
	}
	rules := maps.Clone(p.Web.Rewrite)
	if rules == nil {
		rules = make(map[string]bool)
	}
	if req.Default != nil {
		if *req.Default {
			rules[prefs.RewriteWildcard] = true
		} else {
			delete(rules, prefs.RewriteWildcard)
		}
	}
	if normOrigin != "" {
		if req.Remove {
			delete(rules, normOrigin)
		} else {
			rules[normOrigin] = *req.Enabled
		}
	}
	p.Web.Rewrite = prefs.NormalizeRewrite(rules)
	if err := prefs.Save(dataDir, p); err != nil {
		writeJSONError(w, http.StatusInternalServerError, fmt.Sprintf("save prefs: %v", err))
		return
	}
	rt.proxy.SetRewriteRules(p.Web.Rewrite)

	out := p.Web.Rewrite
	if out == nil {
		out = map[string]bool{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(webRewriteResp{Rewrite: out})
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

func (rt *upRuntime) handleWebRewritePrompt(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSONError(w, http.StatusNotFound, "prompt not found")
		return
	}
	now := time.Now()
	rt.promptMu.Lock()
	p, ok := rt.prompts[id]
	if ok && now.Sub(p.createdAt) > rewritePromptTTL {
		delete(rt.prompts, id)
		ok = false
	}
	rt.promptMu.Unlock()

	if !ok || !validTunnHTTPURL(p.URL) {
		writeJSONError(w, http.StatusNotFound, "prompt not found or expired")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(p)
}

func (rt *upRuntime) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	n := upDefaultLogLines
	if raw := strings.TrimSpace(r.URL.Query().Get("n")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			writeJSONError(w, http.StatusBadRequest, "invalid n parameter")
			return
		}
		n = parsed
	}
	if n > upLogRingCap {
		n = upLogRingCap
	}

	follow := r.URL.Query().Get("follow")
	if follow == "1" || strings.EqualFold(follow, "true") {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		initial, ch, unsub := rt.ring.Subscribe(n)
		defer unsub()

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)

		for _, line := range initial {
			fmt.Fprintf(w, "data: %s\n\n", line)
		}
		flusher.Flush()

		for {
			select {
			case <-r.Context().Done():
				return
			case <-rt.shutdownCh:
				return
			case line, ok := <-ch:
				if !ok {
					return
				}
				fmt.Fprintf(w, "data: %s\n\n", line)
				flusher.Flush()
			}
		}
	}

	lines := rt.ring.Snapshot(n)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(struct {
		Lines []string `json:"lines"`
	}{Lines: lines})
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (rt *upRuntime) deviceStatus() deviceStatus {
	ds := deviceStatus{
		Running:  true,
		Mode:     "none",
		Listen:   rt.addr,
		PanelURL: rt.panelURL(),
		Relay:    rt.relay,
		LogPath:  rt.logPath,
		PAC:      rt.pacURL(),
		PACState: "off",
	}
	installed, mode, unitPath := detectInstalledUpService()
	ds.Installed = installed
	ds.UnitPath = unitPath
	if installed {
		ds.Mode = mode
	} else if rt.foreground {
		ds.Mode = "foreground"
	}

	rt.webMu.Lock()
	ds.WebEnabled = rt.webEnabled
	res := rt.pacResult
	rt.webMu.Unlock()

	if rt.proxy != nil {
		rules := rt.proxy.RewriteRules()
		ds.Rewrite = rules
		wp := prefs.WebPrefs{Rewrite: rules}
		if recents := rt.proxy.RecentOrigins(); len(recents) > 0 {
			ds.RecentOrigins = make([]recentOriginStatus, 0, len(recents))
			for _, ro := range recents {
				enabled, _ := wp.RewriteFor(ro.Origin)
				ds.RecentOrigins = append(ds.RecentOrigins, recentOriginStatus{
					Origin:         ro.Origin,
					LastStatus:     ro.LastStatus,
					RewriteEnabled: enabled,
				})
			}
		}
	}

	if ds.WebEnabled {
		ds.Applied = res.Applied
		ds.Conflicts = res.Conflicts
		ds.Unsupported = res.Unsupported
		ds.UnsupportedReason = res.UnsupportedReason
		switch {
		case res.Unsupported:
			ds.PACState = "unsupported"
			ds.Rules = sysproxy.FormatRules("127.0.0.1", rt.port)
		case len(res.Conflicts) > 0:
			ds.PACState = "conflict"
			ds.Rules = sysproxy.FormatRules("127.0.0.1", rt.port)
		case len(res.Applied) > 0:
			ds.PACState = "active"
		default:
			if _, ok, err := upLoadPACState(upPACStatePath()); err == nil && ok {
				ds.PACState = "active"
			}
		}
	}
	return ds
}

// ── in-memory log ring buffer ───────────────────────────────────────────────

type logRing struct {
	mu      sync.Mutex
	cap     int
	lines   []string
	partial string
	subs    map[chan string]struct{}
}

func newLogRing(capacity int) *logRing {
	if capacity <= 0 {
		capacity = upLogRingCap
	}
	return &logRing{
		cap:   capacity,
		lines: make([]string, 0, capacity),
		subs:  make(map[chan string]struct{}),
	}
}

func (r *logRing) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.partial + string(p)
	for {
		idx := strings.IndexByte(s, '\n')
		if idx < 0 {
			r.partial = s
			break
		}
		line := strings.TrimSuffix(s[:idx], "\r")
		s = s[idx+1:]
		r.appendLocked(line)
	}
	return len(p), nil
}

func (r *logRing) appendLocked(line string) {
	if len(r.lines) >= r.cap {
		copy(r.lines, r.lines[1:])
		r.lines[len(r.lines)-1] = line
	} else {
		r.lines = append(r.lines, line)
	}
	for ch := range r.subs {
		select {
		case ch <- line:
		default:
		}
	}
}

func (r *logRing) snapshotLocked(n int) []string {
	if n <= 0 || len(r.lines) == 0 {
		return []string{}
	}
	start := 0
	if len(r.lines) > n {
		start = len(r.lines) - n
	}
	out := make([]string, len(r.lines)-start)
	copy(out, r.lines[start:])
	return out
}

func (r *logRing) Snapshot(n int) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshotLocked(n)
}

func (r *logRing) Subscribe(n int) ([]string, <-chan string, func()) {
	r.mu.Lock()
	initial := r.snapshotLocked(n)
	ch := make(chan string, 256)
	r.subs[ch] = struct{}{}
	r.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.subs, ch)
			r.mu.Unlock()
		})
	}
	return initial, ch, unsub
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (sw *syncWriter) Write(p []byte) (int, error) {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return sw.w.Write(p)
}

// ── service install / uninstall ─────────────────────────────────────────────

// installUpService writes and starts the platform's user service running
// `<exe> _up --port <port> --relay <relay>` (plus `--log <path>` on Windows).
func installUpService(exe string, port int, relay string, log io.Writer) (path, mode string, err error) {
	home, herr := upUserHome()
	if herr != nil || home == "" {
		return "", "", fmt.Errorf("cannot resolve the home directory: %v", herr)
	}
	spec := usersvc.Spec{
		Description: "tunn up (local device runtime and browser proxy)",
		UnitName:    upUnitName,
		LaunchLabel: upLaunchLabel,
		Argv:        []string{exe, "_up", "--port", strconv.Itoa(port), "--relay", relay},
		Env:         upServiceEnv(),
		LogPath:     upLogPath(),
	}
	opt := usersvc.Options{Run: upRunService, Log: log}

	switch upGOOS {
	case "linux":
		if !upSystemdReachable() {
			return "", "", errors.New("systemd --user is not reachable here; use `tunn up -f` for foreground mode")
		}
		p, err := usersvc.InstallSystemd(home, spec, opt)
		return p, "systemd", err
	case "darwin":
		if !upLaunchdReachable() {
			return "", "", errors.New("the launchd GUI domain is not reachable here; use `tunn up -f` for foreground mode")
		}
		p, err := usersvc.InstallLaunchd(home, spec, opt)
		return p, "launchd", err
	case "windows":
		if !upSchtasksReachable() {
			return "", "", errors.New("Windows Task Scheduler (schtasks) is not reachable here; use `tunn up -f` for foreground mode")
		}
		userID, err := upCurrentUserID()
		if err != nil || userID == "" {
			return "", "", fmt.Errorf("cannot resolve the current user ID: %v", err)
		}
		spec.Argv = append(spec.Argv, "--log", spec.LogPath)
		p, err := usersvc.InstallSchtasks(env.StateDir(), userID, spec, opt)
		return p, "schtasks", err
	default:
		return "", "", fmt.Errorf("tunn up is not supported on %s", upGOOS)
	}
}

func currentUserID() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	if u.Uid != "" {
		return u.Uid, nil
	}
	return u.Username, nil
}

func uninstallUpService() ([]string, error) {
	home, err := upUserHome()
	if err != nil || home == "" {
		return nil, nil
	}
	switch upGOOS {
	case "linux":
		return usersvc.UninstallSystemd(home, upUnitName, upRunService)
	case "darwin":
		return usersvc.UninstallLaunchd(home, upLaunchLabel, upRunService)
	case "windows":
		return usersvc.UninstallSchtasks(env.StateDir(), upUnitName, upRunService)
	}
	return nil, nil
}

// removeLegacyWebService opportunistically stops and removes a leftover
// pre-rename caller web unit if one is installed on disk.
func removeLegacyWebService() ([]string, error) {
	legacyUnit := strings.Join([]string{"tunn", "web"}, "-")
	legacyLabel := strings.Join([]string{"sh", "tunn", "web"}, ".")
	home, err := upUserHome()
	if err != nil || home == "" {
		return nil, nil
	}
	switch upGOOS {
	case "linux":
		if !usersvc.FileExists(usersvc.UnitPath(home, legacyUnit)) {
			return nil, nil
		}
		return usersvc.UninstallSystemd(home, legacyUnit, upRunService)
	case "darwin":
		if !usersvc.FileExists(usersvc.PlistPath(home, legacyLabel)) {
			return nil, nil
		}
		return usersvc.UninstallLaunchd(home, legacyLabel, upRunService)
	case "windows":
		if !usersvc.FileExists(usersvc.TaskXMLPath(env.StateDir(), legacyUnit)) {
			return nil, nil
		}
		return usersvc.UninstallSchtasks(env.StateDir(), legacyUnit, upRunService)
	}
	return nil, nil
}

// upServiceEnv is the environment carried into the unit. It deliberately does
// NOT include SSH_AUTH_SOCK: the daemon relies on the standard user environment
// and ~/.ssh/config.
func upServiceEnv() map[string]string {
	m := map[string]string{
		"TUNN_CACHE": env.CacheDir(),
		"TUNN_STATE": env.StateDir(),
		"TUNN_DATA":  env.DataDir(),
	}
	if ssh := strings.TrimSpace(os.Getenv("TUNN_SSH")); ssh != "" {
		m["TUNN_SSH"] = ssh
	}
	if p := os.Getenv("PATH"); p != "" {
		m["PATH"] = p
	}
	return m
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

func detectInstalledUpService() (installed bool, mode, unitPath string) {
	if home, err := upUserHome(); err == nil && home != "" {
		switch {
		case usersvc.FileExists(usersvc.UnitPath(home, upUnitName)):
			return true, "systemd", usersvc.UnitPath(home, upUnitName)
		case usersvc.FileExists(usersvc.PlistPath(home, upLaunchLabel)):
			return true, "launchd", usersvc.PlistPath(home, upLaunchLabel)
		}
	}
	if taskXML := usersvc.TaskXMLPath(env.StateDir(), upUnitName); usersvc.FileExists(taskXML) {
		return true, "schtasks", taskXML
	}
	return false, "none", ""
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
	if p, err := prefs.Load(env.DataDir()); err == nil {
		ds.WebEnabled = p.Web.Enabled
		ds.Rewrite = p.Web.Rewrite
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
