package main

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	"syscall"
	"time"

	"tunn.sh/internal/dialcli"
	"tunn.sh/internal/env"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/usersvc"
	"tunn.sh/internal/webproxy"
)

// The caller-side `tunn web` stack (PRD #290): a loopback HTTP/CONNECT/PAC
// proxy (internal/webproxy) fronted by a persistent user service, plus the
// system PAC wiring (internal/sysproxy). One `tunn _web` process serves both
// the proxy and the multiplexed `_signal` socket, so a desktop browser and
// `tunn dial` share a single long-lived caller daemon instead of racing
// separate background processes.
const (
	// webUnitName / webLaunchLabel name the installed user service. They are
	// distinct from the node daemon's (`tunn` / `sh.tunn.client`) so a machine
	// can be both a node and a web caller.
	webUnitName    = "tunn-web"
	webLaunchLabel = "sh.tunn.web"

	// webDefaultRelay is the relay `_web` resolves node names against.
	webDefaultRelay = "tunn.sh"

	// webReadyTimeout bounds how long `tunn web on` waits for the freshly
	// started service's PAC endpoint to answer.
	webReadyTimeout = 5 * time.Second
	webReadyPoll    = 100 * time.Millisecond

	// webProbeTimeout bounds the single liveness probe `tunn status` and the
	// ready wait use.
	webProbeTimeout = 500 * time.Millisecond

	// webShutdownWait bounds how long `_web` waits for the `_signal` supervisor
	// to unwind after its context is cancelled.
	webShutdownWait = 2 * time.Second
)

// webDefaultPort is the loopback port the proxy listens on by default. It is a
// var so it can be kept in step with webproxy.DefaultPort.
var webDefaultPort = webproxy.DefaultPort

// Test seams. Real installs use the defaults.
var (
	webGOOS       = runtime.GOOS
	webUserHome   = os.UserHomeDir
	webExecutable = os.Executable

	// webRunService runs a service-manager or networksetup verb to completion
	// and returns its combined output.
	webRunService = func(name string, args ...string) ([]byte, error) {
		return exec.Command(name, args...).CombinedOutput()
	}

	// webSystemdReachable / webLaunchdReachable probe whether the platform's
	// user service manager is reachable at all (internal/usersvc runs the
	// query). Unlike the node, `tunn web` has no detached fallback: with no user
	// service manager it cannot keep the proxy alive, and says so.
	webSystemdReachable  = func() bool { return usersvc.SystemdReachable(webRunService) }
	webLaunchdReachable  = func() bool { return usersvc.LaunchdReachable(webRunService) }
	webSchtasksReachable = func() bool { return usersvc.SchtasksReachable(webRunService) }
	webCurrentUserID     = currentUserID
	webDetachConsole     = detachWebConsole

	// webApplyPAC / webRestorePAC / webLoadState wrap internal/sysproxy so a
	// test never touches the host's network configuration.
	webApplyPAC   = sysproxy.ApplyPAC
	webRestorePAC = sysproxy.RestorePAC
	webLoadState  = sysproxy.LoadState

	// webProbe reports whether a loopback address answers an HTTP GET on
	// /proxy.pac within webProbeTimeout.
	webProbe = probeWeb

	// webWaitReady polls the PAC endpoint until it answers or the timeout
	// elapses.
	webWaitReady = waitWebReady

	// webStartProxy wraps webproxy.Start so the daemon test can run in-process.
	webStartProxy = func(cfg webproxy.Config) (webServer, error) { return webproxy.Start(cfg) }

	// webRunSignal is the `_signal` supervisor the daemon hosts. A test
	// replaces it so the daemon test does not need a real ssh upstream.
	webRunSignal = dialcli.RunSignalProxyPersistent
)

// webServer is the subset of *webproxy.Server the daemon uses.
type webServer interface {
	Addr() string
	PACURL() string
	Close() error
}

// webDaemonConfig configures `tunn _web`.
type webDaemonConfig struct {
	Addr  string // loopback listen address (127.0.0.1:<port>)
	Relay string // relay ssh host the node names resolve against
	Log   io.Writer
}

// webPACStatePath is the file sysproxy records its changes in, so `off` and
// `status` find what `on` applied.
func webPACStatePath() string { return filepath.Join(env.StateDir(), "web-pac.json") }

// runWeb implements the public `tunn web` verb: `on` enables the caller proxy
// and wires the system PAC, `off` reverses both.
func runWeb(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		writeWebUsage(stderr)
		return exitUsage
	}
	switch args[0] {
	case "on":
		return runWebOn(args[1:], stdout, stderr)
	case "off":
		return runWebOff(args[1:], stderr)
	default:
		writeWebUsage(stderr)
		return exitUsage
	}
}

// writeWebUsage prints the two public web usage lines.
func writeWebUsage(w io.Writer) {
	fmt.Fprintln(w, "usage: "+usageWebOn)
	fmt.Fprintln(w, "       "+usageWebOff)
}

// runWebOn installs and starts the persistent `tunn _web` user service, waits
// for its PAC endpoint to answer, then points the system PAC at it (or prints
// the Clash/Surge rules when the desktop is unsupported or a slot conflicts).
func runWebOn(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("web on", usageWebOn, stderr)
	port := fs.Int("port", webDefaultPort, "loopback port for the browser proxy")
	relay := fs.String("relay", webDefaultRelay, "tunn.sh relay address (host or host:port)")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: "+usageWebOn)
		return exitUsage
	}
	if *port < 1 || *port > 65535 {
		fmt.Fprintf(stderr, "tunn.sh: web on: invalid --port %d\n", *port)
		return exitUsage
	}
	exe, err := webExecutable()
	if err != nil || exe == "" {
		fmt.Fprintln(stderr, "tunn.sh: web on: cannot resolve the tunn executable:", err)
		return exitErr
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(*port))
	pacURL := "http://" + addr + "/proxy.pac"

	path, mode, err := installWebService(exe, *port, *relay, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: web on:", err)
		return exitErr
	}
	if err := webWaitReady(addr, webReadyTimeout); err != nil {
		fmt.Fprintf(stderr, "tunn.sh: web on: installed %s (%s) but %s is not answering: %v\n",
			mode, path, pacURL, err)
		fmt.Fprintln(stderr, "tunn.sh: web on: leaving the system PAC untouched")
		return exitErr
	}

	res, err := webApplyPAC(pacURL, webPACStatePath())
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: web on: system PAC:", err)
		return exitErr
	}
	fmt.Fprintln(stdout, "✔ tunn web on")
	fmt.Fprintf(stdout, "  proxy:   http://%s\n", addr)
	fmt.Fprintf(stdout, "  pac:     %s\n", pacURL)
	fmt.Fprintf(stdout, "  service: %s (%s)\n", mode, path)
	switch {
	case res.Unsupported:
		fmt.Fprintf(stdout, "  system PAC: not configured (%s)\n", res.UnsupportedReason)
		writeWebRules(stdout, *port)
	case len(res.Conflicts) > 0:
		fmt.Fprintln(stdout, "  system PAC: left untouched — existing settings conflict:")
		for _, c := range res.Conflicts {
			fmt.Fprintf(stdout, "    - %s · %s: %s\n", c.Target, c.Kind, c.Detail)
		}
		writeWebRules(stdout, *port)
	default:
		fmt.Fprintf(stdout, "  system PAC: applied to %s\n", strings.Join(res.Applied, ", "))
	}
	return 0
}

// writeWebRules prints the ready-to-paste manual rules for when the system PAC
// slot could not be taken.
func writeWebRules(w io.Writer, port int) {
	fmt.Fprintln(w, "  add these rules to your proxy tool, or point the browser at the PAC URL:")
	fmt.Fprintln(w)
	fmt.Fprint(w, sysproxy.FormatRules("127.0.0.1", port))
}

// runWebOff restores the system PAC `tunn web on` applied, then stops and
// removes the user service. It is idempotent.
func runWebOff(args []string, stderr io.Writer) int {
	fs := newFlagSet("web off", usageWebOff, stderr)
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: "+usageWebOff)
		return exitUsage
	}
	restored, skipped, err := webRestorePAC(webPACStatePath())
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: web off: system PAC:", err)
		return exitErr
	}
	for _, s := range restored {
		fmt.Fprintln(stderr, "tunn.sh: restored system PAC on "+s)
	}
	for _, s := range skipped {
		fmt.Fprintln(stderr, "tunn.sh: left "+s+" alone (changed since tunn web on)")
	}
	actions, err := uninstallWebService()
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: web off:", err)
		return exitErr
	}
	if len(actions) == 0 && len(restored) == 0 && len(skipped) == 0 {
		fmt.Fprintln(stderr, "tunn.sh: nothing installed or running; web already off")
		return 0
	}
	for _, a := range actions {
		fmt.Fprintln(stderr, "tunn.sh: "+a)
	}
	fmt.Fprintln(stderr, "tunn.sh: tunn web off")
	return 0
}

// runWebDaemon is the hidden `tunn _web` subcommand: the foreground daemon the
// installed service runs. It serves the loopback proxy and hosts the `_signal`
// socket until SIGINT/SIGTERM.
func runWebDaemon(args []string, stderr io.Writer) int {
	fs := newFlagSet("_web", usageWebInternal, stderr)
	port := fs.Int("port", webDefaultPort, "loopback port for the browser proxy")
	relay := fs.String("relay", webDefaultRelay, "tunn.sh relay address (host or host:port)")
	logPath := fs.String("log", "", "append daemon logs to this file instead of stderr")
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: "+usageWebInternal)
		return exitUsage
	}
	if *port < 1 || *port > 65535 {
		fmt.Fprintf(stderr, "tunn.sh: _web: invalid --port %d\n", *port)
		return exitUsage
	}
	logWriter := stderr
	if *logPath != "" {
		if err := os.MkdirAll(filepath.Dir(*logPath), 0o755); err != nil {
			fmt.Fprintf(stderr, "tunn.sh: _web: cannot create log directory: %v\n", err)
			return exitErr
		}
		f, err := os.OpenFile(*logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			fmt.Fprintf(stderr, "tunn.sh: _web: cannot open log file: %v\n", err)
			return exitErr
		}
		defer f.Close()
		logWriter = f
		webDetachConsole()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg := webDaemonConfig{
		Addr:  net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)),
		Relay: *relay,
		Log:   logWriter,
	}
	return serveWeb(ctx, cfg, logWriter)
}

// serveWeb runs the `tunn _web` daemon body: it starts the loopback proxy and
// hosts the persistent `_signal` supervisor concurrently, then tears both down
// when ctx is cancelled (SIGINT/SIGTERM). It is factored out of runWebDaemon so
// a test can drive the whole lifecycle in-process.
func serveWeb(ctx context.Context, cfg webDaemonConfig, stderr io.Writer) int {
	srv, err := webStartProxy(webproxy.Config{Addr: cfg.Addr, Log: cfg.Log})
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: _web:", err)
		return exitErr
	}
	defer srv.Close()
	if cfg.Log != nil {
		fmt.Fprintf(cfg.Log, "tunn web: proxy on http://%s (pac %s, relay %s)\n", srv.Addr(), srv.PACURL(), cfg.Relay)
	}

	sigCtx, sigCancel := context.WithCancel(ctx)
	defer sigCancel()
	sigErr := make(chan error, 1)
	go func() {
		sigErr <- webRunSignal(sigCtx, dialcli.SignalProxyConfig{Relay: cfg.Relay, Log: cfg.Log})
	}()

	select {
	case <-ctx.Done():
	case err := <-sigErr:
		// The supervisor only returns early on a permanent failure; surface it
		// so the service manager's restart-on-failure rule recovers the daemon.
		if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			fmt.Fprintln(stderr, "tunn.sh: _web: _signal:", err)
			return exitErr
		}
		return 0
	}

	sigCancel()
	select {
	case <-sigErr:
	case <-time.After(webShutdownWait):
	}
	return 0
}

// ── service install / uninstall ─────────────────────────────────────────────

// installWebService writes and starts the platform's user service running
// `<exe> _web --port <port> --relay <relay>` (plus `--log <path>` on Windows),
// returning the artifact path and the supervisor mode ("systemd" / "launchd" /
// "schtasks"). It does NOT inject SSH_AUTH_SOCK into the unit: the daemon
// relies on the standard user environment and ~/.ssh/config, exactly as the
// node daemon does.
//
// Unlike the node's install there is no detached-restart policy and no
// unchanged-unit shortcut: re-running `tunn web on` is meant to rewrite the
// unit and re-assert the service state (internal/usersvc.Options).
func installWebService(exe string, port int, relay string, log io.Writer) (path, mode string, err error) {
	home, herr := webUserHome()
	if herr != nil || home == "" {
		return "", "", fmt.Errorf("cannot resolve the home directory: %v", herr)
	}
	spec := usersvc.Spec{
		Description: "tunn web (caller browser proxy)",
		UnitName:    webUnitName,
		LaunchLabel: webLaunchLabel,
		Argv:        []string{exe, "_web", "--port", strconv.Itoa(port), "--relay", relay},
		Env:         webServiceEnv(),
		LogPath:     filepath.Join(env.StateDir(), "web.log"),
	}
	opt := usersvc.Options{Run: webRunService, Log: log}

	switch webGOOS {
	case "linux":
		if !webSystemdReachable() {
			return "", "", errors.New("systemd --user is not reachable here; tunn web needs a user service manager")
		}
		p, err := usersvc.InstallSystemd(home, spec, opt)
		return p, "systemd", err
	case "darwin":
		if !webLaunchdReachable() {
			return "", "", errors.New("the launchd GUI domain is not reachable here; tunn web needs a logged-in desktop session")
		}
		p, err := usersvc.InstallLaunchd(home, spec, opt)
		return p, "launchd", err
	case "windows":
		if !webSchtasksReachable() {
			return "", "", errors.New("Windows Task Scheduler (schtasks) is not reachable here; tunn web needs a user service manager")
		}
		userID, err := webCurrentUserID()
		if err != nil || userID == "" {
			return "", "", fmt.Errorf("cannot resolve the current user ID: %v", err)
		}
		spec.Argv = append(spec.Argv, "--log", spec.LogPath)
		p, err := usersvc.InstallSchtasks(env.StateDir(), userID, spec, opt)
		return p, "schtasks", err
	default:
		return "", "", fmt.Errorf("tunn web is not supported on %s", webGOOS)
	}
}

// currentUserID returns the current OS user's SID (on Windows) or UID, falling
// back to Username when Uid is empty.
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

// uninstallWebService stops and removes the user service for the current
// platform, returning the actions it took for the caller to print. It is
// idempotent: with nothing installed it returns an empty action list.
func uninstallWebService() ([]string, error) {
	home, err := webUserHome()
	if err != nil || home == "" {
		return nil, nil
	}
	switch webGOOS {
	case "linux":
		return usersvc.UninstallSystemd(home, webUnitName, webRunService)
	case "darwin":
		return usersvc.UninstallLaunchd(home, webLaunchLabel, webRunService)
	case "windows":
		return usersvc.UninstallSchtasks(env.StateDir(), webUnitName, webRunService)
	}
	return nil, nil
}

// webServiceEnv is the environment carried into the unit. It deliberately does
// NOT include SSH_AUTH_SOCK (or any ssh-agent probe): the daemon must run under
// the standard user environment + ~/.ssh/config, not a socket borrowed from the
// installing session.
func webServiceEnv() map[string]string {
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

// ── probing ─────────────────────────────────────────────────────────────────

// waitWebReady polls addr's PAC endpoint until it answers or the timeout
// elapses.
func waitWebReady(addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if webProbe(addr) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("PAC endpoint at %s did not come up", addr)
		}
		time.Sleep(webReadyPoll)
	}
}

// probeWeb reports whether addr answers an HTTP GET on /proxy.pac with 200.
func probeWeb(addr string) bool {
	client := http.Client{Timeout: webProbeTimeout}
	resp, err := client.Get("http://" + addr + "/proxy.pac")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusOK
}

// webListenFromPAC extracts the "host:port" the PAC URL points at, so `status`
// reports the port a previous `tunn web on` chose.
func webListenFromPAC(pacURL string) string {
	u, err := url.Parse(pacURL)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Host
}

// webStatus is the caller-side `tunn web` state `tunn status` reports: whether
// the persistent service is installed/running, where it listens, and what
// system-PAC state sysproxy recorded.
type webStatus struct {
	Installed bool   `json:"installed"`
	Running   bool   `json:"running"`
	Mode      string `json:"mode"`
	UnitPath  string `json:"unit_path,omitempty"`
	Listen    string `json:"listen,omitempty"`
	PAC       string `json:"pac,omitempty"`
	PACState  string `json:"pac_state"`
}

// webStatusReport inspects the caller-side `tunn web` installation: whether the
// service artifact is on disk, whether its PAC endpoint answers, and what
// sysproxy recorded. It is read-only — it never writes state or applies PAC.
func webStatusReport() webStatus {
	ws := webStatus{Mode: "none", PACState: "not-installed"}
	if home, err := webUserHome(); err == nil && home != "" {
		switch {
		case usersvc.FileExists(usersvc.UnitPath(home, webUnitName)):
			ws.Installed, ws.Mode, ws.UnitPath = true, "systemd", usersvc.UnitPath(home, webUnitName)
		case usersvc.FileExists(usersvc.PlistPath(home, webLaunchLabel)):
			ws.Installed, ws.Mode, ws.UnitPath = true, "launchd", usersvc.PlistPath(home, webLaunchLabel)
		}
	}
	if !ws.Installed {
		if taskXML := usersvc.TaskXMLPath(env.StateDir(), webUnitName); usersvc.FileExists(taskXML) {
			ws.Installed, ws.Mode, ws.UnitPath = true, "schtasks", taskXML
		}
	}
	if st, ok, err := webLoadState(webPACStatePath()); err == nil && ok {
		ws.PACState = "active"
		ws.PAC = st.PACURL
		if a := webListenFromPAC(st.PACURL); a != "" {
			ws.Listen = a
		}
	}
	if ws.Listen == "" {
		ws.Listen = net.JoinHostPort("127.0.0.1", strconv.Itoa(webDefaultPort))
	}
	ws.Running = webProbe(ws.Listen)
	return ws
}

// writeWebStatus prints the caller-side `tunn web` summary line.
func writeWebStatus(w io.Writer, ws webStatus) {
	switch {
	case ws.Running:
		fmt.Fprintf(w, "web:     running (%s) · PAC %s\n", ws.Listen, ws.PACState)
	case ws.Installed:
		fmt.Fprintf(w, "web:     installed, stopped (%s) · PAC %s\n", ws.Listen, ws.PACState)
	default:
		fmt.Fprintln(w, "web:     not installed")
	}
}
