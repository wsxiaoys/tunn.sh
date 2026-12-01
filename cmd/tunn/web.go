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
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"tunn.sh/internal/dial"
	"tunn.sh/internal/env"
	"tunn.sh/internal/sysproxy"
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

	// webSystemdReachable probes whether `systemctl --user` can talk to a user
	// manager. show-environment is a side-effect-free query; it fails ("Failed
	// to connect to bus") where there is no user bus.
	webSystemdReachable = func() bool {
		_, err := webRunService("systemctl", "--user", "show-environment")
		return err == nil
	}

	// webLaunchdReachable probes whether this user's launchd GUI domain is
	// reachable (a plain SSH session without a GUI domain has none).
	webLaunchdReachable = func() bool {
		_, err := webRunService("launchctl", "print", fmt.Sprintf("gui/%d", os.Getuid()))
		return err == nil
	}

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
	webRunSignal = dial.RunSignalProxyPersistent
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

// webUnitPath / webPlistPath name the installed service artifact for the
// current platform's conventions (both are checked by status regardless of the
// running OS, so a status read on a foreign platform is still sensible).
func webUnitPath(home string) string {
	return filepath.Join(home, ".config", "systemd", "user", webUnitName+".service")
}

func webPlistPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", webLaunchLabel+".plist")
}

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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg := webDaemonConfig{
		Addr:  net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)),
		Relay: *relay,
		Log:   stderr,
	}
	return serveWeb(ctx, cfg, stderr)
}

// serveWeb runs the `tunn _web` daemon body: it starts the loopback proxy and
// hosts the persistent `_signal` supervisor concurrently, then tears both down
// when ctx is cancelled (SIGINT/SIGTERM). It is factored out of runWebDaemon so
// a test can drive the whole lifecycle in-process.
func serveWeb(ctx context.Context, cfg webDaemonConfig, stderr io.Writer) int {
	srv, err := webStartProxy(webproxy.Config{Addr: cfg.Addr, Relay: cfg.Relay, Log: cfg.Log})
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
		sigErr <- webRunSignal(sigCtx, dial.SignalProxyConfig{Relay: cfg.Relay, Log: cfg.Log})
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
// `<exe> _web --port <port> --relay <relay>`, returning the artifact path and
// the supervisor mode ("systemd" / "launchd"). It does NOT inject SSH_AUTH_SOCK
// into the unit: the daemon relies on the standard user environment and
// ~/.ssh/config, exactly as the node daemon does.
func installWebService(exe string, port int, relay string, log io.Writer) (path, mode string, err error) {
	home, herr := webUserHome()
	if herr != nil || home == "" {
		return "", "", fmt.Errorf("cannot resolve the home directory: %v", herr)
	}
	args := []string{exe, "_web", "--port", strconv.Itoa(port), "--relay", relay}
	envMap := webServiceEnv()
	logPath := filepath.Join(env.StateDir(), "web.log")

	switch webGOOS {
	case "linux":
		if !webSystemdReachable() {
			return "", "", errors.New("systemd --user is not reachable here; tunn web needs a user service manager")
		}
		p := webUnitPath(home)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return "", "", err
		}
		if err := os.WriteFile(p, []byte(systemdWebUnit(args, envMap)), 0o644); err != nil {
			return "", "", err
		}
		if err := webService("systemctl", "--user", "daemon-reload"); err != nil {
			return p, "systemd", err
		}
		if err := webService("systemctl", "--user", "enable", "--now", webUnitName); err != nil {
			return p, "systemd", err
		}
		return p, "systemd", nil
	case "darwin":
		if !webLaunchdReachable() {
			return "", "", errors.New("the launchd GUI domain is not reachable here; tunn web needs a logged-in desktop session")
		}
		p := webPlistPath(home)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return "", "", err
		}
		if err := os.WriteFile(p, []byte(launchdWebPlist(args, envMap, logPath)), 0o644); err != nil {
			return "", "", err
		}
		if err := launchdWebLoad(fmt.Sprintf("gui/%d", os.Getuid()), p); err != nil {
			return p, "launchd", err
		}
		return p, "launchd", nil
	default:
		return "", "", fmt.Errorf("tunn web is not supported on %s", webGOOS)
	}
}

// uninstallWebService stops and removes the user service for the current
// platform, returning the actions it took for the caller to print. It is
// idempotent: with nothing installed it returns an empty action list.
func uninstallWebService() ([]string, error) {
	home, err := webUserHome()
	if err != nil || home == "" {
		return nil, nil
	}
	var actions []string
	switch webGOOS {
	case "linux":
		p := webUnitPath(home)
		if fileExists(p) {
			if webSystemdReachable() {
				if err := webService("systemctl", "--user", "disable", "--now", webUnitName); err != nil {
					return actions, err
				}
				actions = append(actions, "stopped and disabled "+webUnitName+".service")
			}
			if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
				return actions, err
			}
			actions = append(actions, "removed "+p)
			if webSystemdReachable() {
				if err := webService("systemctl", "--user", "daemon-reload"); err != nil {
					return actions, err
				}
				actions = append(actions, "reloaded the systemd user manager")
			}
		}
	case "darwin":
		p := webPlistPath(home)
		if fileExists(p) {
			if webLaunchdReachable() {
				_, _ = webRunService("launchctl", "bootout", fmt.Sprintf("gui/%d", os.Getuid())+"/"+webLaunchLabel)
				actions = append(actions, "booted out "+webLaunchLabel)
			}
			if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
				return actions, err
			}
			actions = append(actions, "removed "+p)
		}
	}
	return actions, nil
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

// systemdWebUnit renders the Linux user unit. Environment keys are emitted in
// sorted order so two installs with the same inputs are byte-identical.
func systemdWebUnit(args []string, envMap map[string]string) string {
	var b strings.Builder
	b.WriteString("[Unit]\nDescription=tunn web (caller browser proxy)\nAfter=network-online.target\n\n[Service]\n")
	for _, k := range sortedKeys(envMap) {
		fmt.Fprintf(&b, "Environment=%s\n", systemdQuote(k+"="+envMap[k]))
	}
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = systemdQuote(a)
	}
	fmt.Fprintf(&b, "ExecStart=%s\nRestart=on-failure\nRestartSec=5\n", strings.Join(q, " "))
	b.WriteString("\n[Install]\nWantedBy=default.target\n")
	return b.String()
}

// launchdWebPlist renders the macOS LaunchAgent. Environment keys are emitted
// in sorted order so an unchanged install reproduces the file byte for byte.
func launchdWebPlist(args []string, envMap map[string]string, logPath string) string {
	x := htmlEscape
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
		`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n" +
		"<plist version=\"1.0\"><dict>\n" +
		"  <key>Label</key><string>" + webLaunchLabel + "</string>\n" +
		"  <key>ProgramArguments</key><array>\n")
	for _, a := range args {
		b.WriteString("    <string>" + x(a) + "</string>\n")
	}
	b.WriteString("  </array>\n  <key>EnvironmentVariables</key><dict>\n")
	for _, k := range sortedKeys(envMap) {
		b.WriteString("    <key>" + x(k) + "</key><string>" + x(envMap[k]) + "</string>\n")
	}
	b.WriteString("  </dict>\n" +
		"  <key>RunAtLoad</key><true/>\n" +
		"  <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>\n" +
		"  <key>ThrottleInterval</key><integer>10</integer>\n" +
		"  <key>StandardOutPath</key><string>" + x(logPath) + "</string>\n" +
		"  <key>StandardErrorPath</key><string>" + x(logPath) + "</string>\n" +
		"</dict></plist>\n")
	return b.String()
}

// launchdWebLoad (re)loads the agent: bootout the old job (stopping any running
// daemon, ignoring "not found"), then bootstrap the new plist, retrying while
// launchd reports the old job is still going away.
func launchdWebLoad(domain, path string) error {
	_, _ = webRunService("launchctl", "bootout", domain+"/"+webLaunchLabel)
	for try := 0; ; try++ {
		out, err := webRunService("launchctl", "bootstrap", domain, path)
		if err == nil {
			return nil
		}
		if try >= 20 {
			return fmt.Errorf("launchctl bootstrap: %v: %s", err, out)
		}
		time.Sleep(250 * time.Millisecond)
	}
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

// ── small helpers ───────────────────────────────────────────────────────────

// webService runs a service-manager verb and wraps a failure with the command
// and its output.
func webService(name string, args ...string) error {
	out, err := webRunService(name, args...)
	if err != nil {
		return fmt.Errorf("%s: %v: %s", strings.Join(append([]string{name}, args...), " "), err, out)
	}
	return nil
}

// systemdQuote double-quotes s for a unit file, escaping systemd's own
// specifiers ("%") and variable expansion ("$").
func systemdQuote(s string) string {
	q := fmt.Sprintf("%q", s)
	q = strings.ReplaceAll(q, "%", "%%")
	return strings.ReplaceAll(q, "$", "$$")
}

// sortedKeys returns a map's keys in sorted order.
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// fileExists reports whether path names an existing file (or a symlink to one).
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// htmlEscape escapes the plist's XML metacharacters.
func htmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&#34;", "'", "&#39;")
	return r.Replace(s)
}
