// Package node is the `tunn` client (the node side of tunn.sh): it dials out
// to tunn.sh with stock `ssh` (subsystem `tunn.sh`), runs a yamux stream mux
// on that channel, and serves each relayed stream with an embedded SSH
// server, so callers' `ssh <name>.tunn` sessions are end-to-end
// encrypted.
package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/buildinfo"
	"tunn.sh/internal/env"
	"tunn.sh/internal/mdns"
	"tunn.sh/internal/muxer"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/netwin"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/stun"
)

// Config configures a node.
type Config struct {
	Server   string   // tunn.sh address: "host" or "host:port"
	SSH      []string // ssh command prefix, e.g. ["ssh", "-i", "key"]
	CacheDir string   // ~/.cache/tunn.sh — regenerable (the self-updated binary)
	StateDir string   // ~/.local/state/tunn.sh — runtime state (daemon pid/log/status); deletable
	DataDir  string   // ~/.local/share/tunn.sh — durable user data (host key); "" = unset
	Shell    string   // command for plain interactive logins ("" = login shell)
	Log      io.Writer

	// StunPrimary and StunSecondary configure the rung-2 STUN gather (the
	// node's srflx mapping and symmetric-NAT check). Empty derives defaults:
	// primary = the relay host at :3478 (or "off" for a loopback relay),
	// secondary = stun.cloudflare.com:3478. "off" disables WAN STUN. The
	// env vars TUNN_STUN / TUNN_STUN_SECONDARY override them.
	StunPrimary   string
	StunSecondary string

	// NoRelay opts a node out of serving as an in-room peer relay (rung 3):
	// it does not advertise the StreamRelay capability, so the server never
	// picks it as R. Set by `tunn connect --peer-relay=false` / TUNN_PEER_RELAY=0.
	NoRelay bool

	// NoMDNS opts a node out of mDNS LAN peer advertising/discovery. Set by
	// `tunn connect --mdns=false` / `tunn _daemon --mdns=false` / TUNN_MDNS=0.
	NoMDNS bool

	// Room and NodeName optionally seed the node's room and name before the
	// first relay welcome (overridden when welcome arrives; fallback: TUNN_ROOM
	// and TUNN_NODE), so mDNS LAN discovery and off-relay direct links work
	// even if the relay is unreachable at startup.
	Room     string
	NodeName string

	// hooks injects test seams without mutating package-level state. Nil in
	// production; every accessor on *nodeHooks is nil-safe.
	hooks *nodeHooks

	// sshFallback records whether the current relay connection is riding the
	// :443 WebSocket bridge so self-upgrade downloads take the same fallback.
	sshFallback bool

	// downloadURL is the HTTPS client binary URL advertised in TypeWelcome.
	// When non-empty, downloadSelf fetches over HTTPS instead of SSH download.
	downloadURL string
}

const (
	// defaultInitialBackoff is the delay before the first retry, doubled on
	// each consecutive failure up to 30s.
	defaultInitialBackoff = time.Second

	// defaultNetmonPingTimeout bounds the liveness probe a network change
	// triggers on the live relay tunnel.
	defaultNetmonPingTimeout = 2 * time.Second
)

// nodeHooks holds optional test seams injected through Config.hooks. A nil
// *nodeHooks (and any nil/zero field on it) falls back to the real production
// implementation via the nil-safe accessor methods below.
type nodeHooks struct {
	initialBackoff    time.Duration
	connectOnce       func(context.Context, Config, *innerServer, *directLink, *bool, bool) error
	subscribeNetmon   func(context.Context) (<-chan netmon.Change, func())
	netmonPingTimeout time.Duration
	ssh443Mode        func() string
	selfBuild         func() string
	execPath          func() (string, error)
	execSelf          func(string, []string, []string) error
	downloadClient    func(context.Context, Config, string) error
	preflightCheck    func(context.Context, string) error
	renameFile        func(string, string) error
	reapChildren      func(time.Duration)
	mdnsTransports    []mdns.Transport
}

func (h *nodeHooks) backoff() time.Duration {
	if h != nil && h.initialBackoff > 0 {
		return h.initialBackoff
	}
	return defaultInitialBackoff
}

func (h *nodeHooks) connect() func(context.Context, Config, *innerServer, *directLink, *bool, bool) error {
	if h != nil && h.connectOnce != nil {
		return h.connectOnce
	}
	return runOnce
}

func (h *nodeHooks) netmon() func(context.Context) (<-chan netmon.Change, func()) {
	if h != nil && h.subscribeNetmon != nil {
		return h.subscribeNetmon
	}
	return netmon.Subscribe
}

func (h *nodeHooks) pingTimeout() time.Duration {
	if h != nil && h.netmonPingTimeout > 0 {
		return h.netmonPingTimeout
	}
	return defaultNetmonPingTimeout
}

func (h *nodeHooks) ssh443Policy(dataDir string) string {
	if h != nil && h.ssh443Mode != nil {
		return h.ssh443Mode()
	}
	return ssh443Mode(dataDir)
}

func (h *nodeHooks) build() string {
	if h != nil && h.selfBuild != nil {
		return h.selfBuild()
	}
	return defaultSelfBuild()
}

func (h *nodeHooks) executable() func() (string, error) {
	if h != nil && h.execPath != nil {
		return h.execPath
	}
	return os.Executable
}

func (h *nodeHooks) exec() func(string, []string, []string) error {
	if h != nil && h.execSelf != nil {
		return h.execSelf
	}
	return syscall.Exec
}

func (h *nodeHooks) download() func(context.Context, Config, string) error {
	if h != nil && h.downloadClient != nil {
		return h.downloadClient
	}
	return downloadSelf
}

func (h *nodeHooks) preflight() func(context.Context, string) error {
	if h != nil && h.preflightCheck != nil {
		return h.preflightCheck
	}
	return selfupdate.Preflight
}

func (h *nodeHooks) rename() func(string, string) error {
	if h != nil && h.renameFile != nil {
		return h.renameFile
	}
	return os.Rename
}

func (h *nodeHooks) reap() func(time.Duration) {
	if h != nil && h.reapChildren != nil {
		return h.reapChildren
	}
	return reapChildren
}

// FatalError is a server-side refusal — revoked, replaced, room closed — so
// retrying will not help. `tunn _daemon` exits 0 for it (see
// cmd/tunn.runDaemon), which is how a supervisor is told to leave the node
// down: there is nothing left for it to try.
type FatalError struct{ Msg string }

func (e *FatalError) Error() string { return "tunn.sh: " + e.Msg }

// DaemonRunningError reports that another daemon already holds this state
// dir's single-instance lock ($state/daemon.pid). Run returns it before doing
// any work, so the caller must exit without a restart — the same treatment as
// FatalError, and for the same reason: the node is either already running or
// not wanted, so a supervisor that restarts on failure must not restart this.
// `tunn _daemon` therefore exits 0 for it and prints the message; the exit code
// says "nothing left to do", not "failed". That is the one rule systemd
// (Restart=on-failure) and launchd (KeepAlive{SuccessfulExit:false}) share, and
// launchd has no exit-code allowlist to express it with anyway.
type DaemonRunningError struct{ PID int }

func (e *DaemonRunningError) Error() string {
	if e.PID > 0 {
		return fmt.Sprintf("tunn.sh: another node is already running (pid %d); exiting", e.PID)
	}
	return "tunn.sh: another node is already running; exiting"
}

// Run connects to tunn.sh and serves until ctx is cancelled or the server
// refuses the node. Disconnects — and a transient failure before the first
// successful handshake — are retried with backoff.
//
// It first takes the single-instance lock on $state/daemon.pid (lockDaemon) and
// holds it for the whole process lifetime, so a supervised or detached node is
// protected against a second start even though only `connect` used to hold a
// lock (and only during install). A second instance exits with
// DaemonRunningError instead of fighting the first over the room key.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Log == nil {
		cfg.Log = os.Stderr
	}
	// launchd (StandardOutPath / StandardErrorPath) and the detached launcher
	// (`>> $state/daemon.log`) hand the node a log file to write into for the
	// process's whole life. This is the one place that sees both the config and
	// the process's own stderr, so it is where that file is bounded: when
	// stderr IS $state/daemon.log, log through a rotating writer instead. A
	// systemd --user node (stderr is journald's socket) and an interactive
	// `tunn connect -f` (stderr is the terminal) are not files we own, so they are
	// left exactly as they were.
	if rl := daemonRotatingLog(cfg); rl != nil {
		defer rl.Close()
		cfg.Log = rl
	}
	lock, err := lockDaemon(cfg.StateDir)
	if err != nil {
		return err
	}
	defer lock.release()
	if err := CheckIdentity(cfg); err != nil {
		return &FatalError{Msg: err.Error()}
	}
	// Live runtime state: once we hold the lock we own $state/daemon.json and
	// remove it on a clean exit, so a stopped daemon leaves no stale file for
	// Status to misread (it reads the file only while the flock is held).
	status := newStatusWriter(cfg.StateDir)
	defer status.remove()
	defer muxer.Close()
	// The host key is the node's long-lived identity — callers pin it in
	// known_hosts — so it lives in the durable data dir, not the
	// state dir: wiping $state (logs, pid, live status) must never destroy
	// identity. There is no fallback to the state dir: a node with no
	// resolvable data dir cannot keep an identity, so it refuses to start.
	if cfg.DataDir == "" {
		return errors.New("host key: no data dir ($TUNN_DATA, $XDG_DATA_HOME and $HOME all unset)")
	}
	hostKey, err := loadOrCreateHostKey(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("host key: %w", err)
	}
	srv := newInnerServer(hostKey, cfg.Shell)
	srv.ctx = ctx
	srv.log = cfg.Log
	srv.status = status

	// Session resume lives for the whole process (not one relay connection), so
	// a resumed session survives a relay reconnect. Start it before dialing.
	srv.enableResume()
	defer srv.closeResume()

	// Bind the direct listener once for the process lifetime, before dialing
	// the relay, so the candidate port is known at hello time and a caller's
	// direct session survives a relay reconnect. The rung-2 UDP/QUIC socket
	// and the rung-1 TCP shim share one port. A missing listener just means no
	// direct candidates (relay still works).
	direct := listenDirect(srv, cfg.Log, stunConfigFor(cfg))
	if direct != nil {
		direct.status = status
		direct.subscribeNetmon = cfg.hooks.netmon()
		direct.mdnsEnabled = !cfg.NoMDNS && env.Bool("TUNN_MDNS", true)
		if cfg.hooks != nil && len(cfg.hooks.mdnsTransports) > 0 {
			direct.mdnsTransports = cfg.hooks.mdnsTransports
		}
		initRoom := strings.TrimSpace(cfg.Room)
		if initRoom == "" {
			initRoom = strings.TrimSpace(os.Getenv("TUNN_ROOM"))
		}
		initName := strings.TrimSpace(cfg.NodeName)
		if initName == "" {
			initName = strings.TrimSpace(os.Getenv("TUNN_NODE"))
		}
		if initRoom != "" || initName != "" {
			direct.setRoom(initRoom, initName)
		}
		srv.direct = direct
		defer direct.Close()
		go direct.serve(ctx)
	}

	// Start the muxer agent observer for the process lifetime so per-tab since
	// timestamps survive a relay reconnect.
	agents := newAgentObserver(cfg.Shell, hostKey, cfg.Log)
	srv.agents = agents
	go agents.serve(ctx)

	// Watch local network changes and host sleep/wake for the whole process, so
	// a laptop that wakes or switches Wi-Fi recovers at once: the backoff sleeps
	// below wake on an event, and a live tunnel is probed for liveness instead
	// of waiting out OpenSSH's ServerAlive (up to 45s). A nil change stream (a
	// test that disables the seam) leaves both paths at their plain ctx/timeout.
	changes, unsubNetmon := cfg.hooks.netmon()(ctx)
	if unsubNetmon != nil {
		defer unsubNetmon()
	}
	srv.watch = changes

	everConnected := false
	initBackoff := cfg.hooks.backoff()
	backoff := initBackoff
	// useFallback starts set when the policy forces :443; in auto mode any
	// direct :22 failure before handshake flips it on and the node retries over
	// :443 immediately without sleeping. On roam or backoff wake it re-arms so
	// moving back to an open network recovers :22.
	useFallback, triedFallback := resetSSH443(cfg)
	for {
		start := time.Now()
		attemptConnected := false
		err := cfg.hooks.connect()(ctx, cfg, srv, direct, &attemptConnected, useFallback)
		if attemptConnected {
			everConnected = true
		}
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, errTunnelNetChanged) {
			// watchTunnel tore the relay tunnel down because a netmon event
			// (a wake or an interface switch) left it half-open. It is a
			// deliberate teardown, not a relay outage: reset the backoff and
			// re-arm :22 -> :443 probing so a roam recovers :22 or falls back
			// to :443 at once.
			fmt.Fprintf(cfg.Log, "tunn.sh: relay tunnel torn down after a network change; reconnecting now\n")
			backoff = initBackoff
			useFallback, triedFallback = resetSSH443(cfg)
			continue
		}
		var fatal *FatalError
		if errors.As(err, &fatal) {
			return err
		}
		if !attemptConnected {
			// Direct :22 failure in auto mode: retry over :443 at once,
			// without sleeping, whether this is the initial connect or a
			// reconnect after roaming onto a :22-blocked network.
			if mode := cfg.hooks.ssh443Policy(cfg.DataDir); mode == "auto" && !triedFallback && ssh443Applies(cfg) {
				triedFallback = true
				useFallback = true
				fmt.Fprintf(cfg.Log, "tunn.sh: could not reach %s over :22 (%v); retrying over :443\n",
					cfg.Server, errOr(err, "closed"))
				continue
			}
		}
		if !everConnected {
			if err == nil {
				err = errors.New("connection closed")
			}
			// A transient failure before the first successful handshake is
			// not fatal: in detached/container mode there is no supervisor to
			// restart us, so a startup DNS/network blip would otherwise kill
			// the node until a human re-runs `connect`. Retry with backoff
			// instead (a genuine refusal already returned above).
			fmt.Fprintf(cfg.Log, "tunn.sh: could not connect to %s (%v); retrying in %s\n",
				cfg.Server, err, backoff)
			status.reconnecting(liveStatus{
				Relay:     cfg.Server,
				Transport: transportLabel(useFallback),
				LastError: err.Error(),
				RetryIn:   backoff.String(),
			})
		} else {
			if attemptConnected && time.Since(start) > time.Minute {
				backoff = initBackoff
			}
			fmt.Fprintf(cfg.Log, "tunn.sh: disconnected (%v); reconnecting in %s\n", errOr(err, "closed"), backoff)
			status.reconnecting(liveStatus{
				Relay:     cfg.Server,
				Transport: transportLabel(useFallback),
				LastError: errOr(err, "closed"),
				RetryIn:   backoff.String(),
			})
		}
		if !waitReconnect(ctx, cfg.Log, &changes, &backoff, initBackoff) {
			return nil
		}
		// Re-arm :22 -> :443 probing after waking from backoff or a network
		// change so moving back to an open network recovers :22 (while a
		// blocked :22 falls back immediately to :443 without sleeping).
		useFallback, triedFallback = resetSSH443(cfg)
	}
}

func resetSSH443(cfg Config) (useFallback, triedFallback bool) {
	if !ssh443Applies(cfg) {
		return false, false
	}
	if cfg.hooks.ssh443Policy(cfg.DataDir) == "always" {
		return true, true
	}
	return false, false
}

func waitReconnect(ctx context.Context, log io.Writer, changes *<-chan netmon.Change, backoff *time.Duration, initBackoff time.Duration) bool {
	timer := time.NewTimer(jitterBackoff(*backoff))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case ch, ok := <-watchChanges(*changes):
			if !ok {
				*changes = nil
				continue
			}
			// The network came back (a wake from sleep, a Wi-Fi switch):
			// retry at once with a fresh backoff rather than waiting out the
			// rest of the timer.
			fmt.Fprintf(log, "tunn.sh: network changed (%s); reconnecting now\n", ch.Reason)
			*backoff = initBackoff
			return true
		case <-timer.C:
			*backoff = min(*backoff*2, 30*time.Second)
			return true
		}
	}
}

func errOr(err error, s string) string {
	if err == nil {
		return s
	}
	return err.Error()
}

// jitterBackoff applies ±20% random jitter to a reconnect delay, so the many
// nodes that lost an edge at the same instant (its restart) do not reconnect in
// lockstep and stampede it as it comes back.
func jitterBackoff(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64()))
}

// watchChanges returns the change channel, or a nil channel — which blocks
// forever in a select — when there is none, so a test that disables the seam
// keeps the plain ctx/timeout select.
func watchChanges(changes <-chan netmon.Change) <-chan netmon.Change {
	return changes
}

// errTunnelNetChanged is returned by runOnce when watchTunnel tore the live
// relay tunnel down because a netmon event (a host wake or an interface switch)
// left it half-open. Run treats it like a deliberate teardown — reset the
// backoff and reconnect at once — rather than a relay outage to back off from.
var errTunnelNetChanged = errors.New("relay tunnel torn down after a network change")

// probeSession reports whether the yamux session answers a Ping within timeout
// (defaulting to defaultNetmonPingTimeout when <= 0). A half-open SSH pipe — a
// laptop that slept, or a Wi-Fi switch the relay leg did not ride out — never
// answers, which is exactly the dead link OpenSSH's ServerAlive would otherwise
// take up to 45s to notice.
func probeSession(sess *yamux.Session, timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = defaultNetmonPingTimeout
	}
	done := make(chan error, 1)
	go func() { _, err := sess.Ping(); done <- err }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err == nil
	case <-timer.C:
		return false
	}
}

// watchTunnel supervises a live relay session against local network changes. On
// each netmon event it pings the session: a tunnel that answers is left
// undisturbed (a roam the relay leg already rode out), one that does not is
// torn down via teardown, so runOnce returns at once and Run reconnects
// immediately instead of waiting out ServerAlive. changes is the shared netmon
// change stream (nil disables the watcher); done ends the watcher when runOnce
// returns for any other reason.
func watchTunnel(ctx context.Context, sess *yamux.Session, changes <-chan netmon.Change, pingTimeout time.Duration, log io.Writer, teardown func(), done <-chan struct{}) {
	if changes == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case ch, ok := <-changes:
			if !ok {
				return
			}
			if probeSession(sess, pingTimeout) {
				continue
			}
			fmt.Fprintf(log, "tunn.sh: relay tunnel unresponsive after network change (%s); reconnecting\n", ch.Reason)
			teardown()
			return
		}
	}
}

// sshDialArgs builds the ssh argument vector (excluding argv[0]) for dialing
// the relay, sharing identity flags, fallback ProxyCommand, port, and host
// between the long-lived tunnel and one-shot client downloads.
func sshDialArgs(cfg Config, fallback bool, opts, remote []string) []string {
	host, port := splitServer(cfg.Server)
	var args []string
	if len(cfg.SSH) > 1 {
		args = append(args, cfg.SSH[1:]...)
	}
	args = append(args, "-T")
	args = append(args, opts...)
	if fallback {
		args = append(args, "-o", "ProxyCommand="+ssh443ProxyCommand(cfg))
	} else {
		args = append(args, "-o", "ProxyCommand=none")
	}
	if port != "" {
		args = append(args, "-p", port)
	}
	args = append(args, host)
	return append(args, remote...)
}

// sshArgs builds the stock ssh invocation opening the node subsystem. When
// fallback is set, ssh reaches the relay through the :443 WebSocket bridge
// (a ProxyCommand) instead of a direct TCP :22 connection.
func sshArgs(cfg Config, fallback bool) []string {
	return sshDialArgs(cfg, fallback,
		[]string{"-s", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3"},
		[]string{proto.Subsystem},
	)
}

// CheckIdentity verifies that the SSH identity key stock ssh would use for
// cfg.Server is usable unattended (unencrypted or loaded in ssh-agent).
func CheckIdentity(cfg Config) error {
	host, port := splitServer(cfg.Server)
	if host == "" {
		return nil
	}
	return ssh443.CheckIdentity(sshresolve.ResolveIdentity(cfg.SSH, host, port))
}

// RelayHost is the relay's ssh host (no port) from a "host[:port]" server
// address.
func RelayHost(server string) string {
	host, _ := splitServer(server)
	return host
}

// splitServer splits a "host[:port]" server address into its host and port.
func splitServer(server string) (host, port string) {
	host = server
	if i := strings.LastIndex(server, ":"); i > 0 && !strings.HasSuffix(server, "]") {
		host, port = server[:i], server[i+1:]
	}
	return strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"), port
}

// stunConfigFor derives the node's STUN configuration from Config and the
// environment via internal/stun, the one derivation the node, `tunn dial` and
// `tunn netcheck` share. A loopback relay (a test or a local run) disables WAN
// STUN: the relay host is not a STUN server and no public mapping exists.
func stunConfigFor(cfg Config) StunConfig {
	primary, secondaries := stun.ResolveLegs(stun.LegsConfig{
		Primary:   cfg.StunPrimary,
		Secondary: cfg.StunSecondary,
		RelayHost: RelayHost(cfg.Server),
	})
	return StunConfig{Primary: primary, Secondaries: secondaries}
}

// pipeConn joins an ssh subprocess's stdout/stdin into one stream.
type pipeConn struct {
	io.Reader
	io.WriteCloser
	cmd *exec.Cmd
}

func (p *pipeConn) Close() error {
	_ = p.WriteCloser.Close()
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	return nil
}

// yamuxConfig is the node's dial-out yamux session configuration: the defaults
// plus the raised stream window, so the node<->edge tunnel is not throttled to
// window/RTT on a high-BDP link (see netwin). The edge's Mesh.Serve uses the
// same window.
func yamuxConfig() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.KeepAliveInterval = netwin.SessionKeepAlive
	cfg.MaxStreamWindowSize = netwin.SessionStreamWindow
	return cfg
}

func runOnce(ctx context.Context, cfg Config, srv *innerServer, direct *directLink, connected *bool, fallback bool) error {
	cmd := exec.CommandContext(ctx, cfg.SSH[0], sshArgs(cfg, fallback)...)
	cmd.Stderr = cfg.Log
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start ssh: %w", err)
	}
	trackChild(cmd)
	waitErr := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		untrackChild(cmd)
		waitErr <- err
	}()
	conn := &pipeConn{Reader: stdout, WriteCloser: stdin, cmd: cmd}

	sess, err := yamux.Client(conn, yamuxConfig())
	if err != nil {
		conn.Close()
		return err
	}
	defer sess.Close()

	// Probe the live tunnel on every local network change: a session that
	// stops answering is torn down at once — the yamux session closed and the
	// ssh child killed — so this function returns and Run reconnects
	// immediately, instead of the node serving nothing on a half-open socket
	// until OpenSSH's ServerAlive fires 45s later. netChanged marks that the
	// teardown was this watcher's doing, so the sentinel below lets Run skip
	// the reconnect backoff.
	tunnelDone := make(chan struct{})
	defer close(tunnelDone)
	var netChanged atomic.Bool
	go watchTunnel(ctx, sess, srv.watch, cfg.hooks.pingTimeout(), cfg.Log, func() {
		netChanged.Store(true)
		_ = conn.Close()
		_ = sess.Close()
	}, tunnelDone)

	result := make(chan error, 1)
	go func() {
		result <- handshake(sess, cfg, srv, direct, connected, fallback)
	}()

	select {
	case err := <-result:
		if netChanged.Load() {
			return errTunnelNetChanged
		}
		return err
	case err := <-waitErr:
		// ssh exited (network / auth failure, or the server hung up).
		sess.Close()
		if netChanged.Load() {
			return errTunnelNetChanged
		}
		select {
		case herr := <-result:
			if herr != nil {
				var fatal *FatalError
				if errors.As(herr, &fatal) {
					return herr
				}
			}
		case <-time.After(100 * time.Millisecond):
		}
		if err == nil {
			return errors.New("ssh exited")
		}
		return fmt.Errorf("ssh: %w", err)
	}
}

// handshake runs the control stream and the accept loop.
func handshake(sess *yamux.Session, cfg Config, srv *innerServer, direct *directLink, connected *bool, fallback bool) error {
	st, err := sess.OpenStream()
	if err != nil {
		return err
	}
	ctrl := proto.NewConn(st)
	if err := ctrl.Send(proto.Msg{
		Type:       proto.TypeHello,
		Version:    proto.Version,
		HostKey:    srv.hostKeyString(),
		Platform:   runtime.GOOS + "/" + runtime.GOARCH,
		Shell:      cfg.Shell,
		Streams:    advertisedStreams(direct, cfg.NoRelay, srv.resume != nil),
		Candidates: direct.candidates(),
		NAT:        direct.natClass(),
		Client:     clientBuild(cfg),
	}); err != nil {
		return err
	}
	w, err := ctrl.Recv()
	if err != nil {
		return fmt.Errorf("handshake: %w", err)
	}
	switch w.Type {
	case proto.TypeError:
		return &FatalError{w.Error}
	case proto.TypeWelcome:
	default:
		return fmt.Errorf("handshake: unexpected %q", w.Type)
	}
	// From here a STUN-driven srflx change can push a live candidates refresh
	// on this stream; clear it when the connection ends.
	direct.setControl(ctrl)
	defer direct.setControl(nil)
	// Inject room ID, live-counts opt-in, and authorized recipients BEFORE
	// attaching the control stream so the initial sealed agent snapshot has
	// them populated.
	srv.agents.setRoom(w.Room, w.Name)
	direct.setRoom(w.Room, w.Name)
	srv.agents.setLiveCounts(w.LiveCounts)
	srv.setKeys(w.AuthorizedKeys)
	srv.agents.setControl(ctrl)
	defer srv.agents.setControl(nil)

	// Record the live connection for `tunn status` (best-effort; the writer
	// drops any error). The direct fields are re-refreshed later by the STUN
	// keepalive via statusWriter.updateDirect, so a not-yet-complete first
	// gather here just shows the port with no NAT class yet.
	if srv.status != nil {
		nat, port, cands := "", 0, 0
		if direct != nil {
			nat, port = direct.natClass(), direct.port
			cands = len(direct.candidates())
		}
		srv.status.connected(liveStatus{
			Room:       w.Room,
			Node:       w.Name,
			Relay:      cfg.Server,
			Transport:  transportLabel(fallback),
			NAT:        nat,
			DirectPort: port,
			Candidates: cands,
			Shell:      cfg.Shell,
			Since:      time.Now(),
		})
	}
	// The agent skill is rendered locally from the embedded template using the
	// validated room ID from the welcome, refreshed on every connect when
	// enabled in prefs.
	if p, _ := prefs.Load(cfg.DataDir); p.Skill && w.Room != "" {
		if err := installSkill(w.Room); err != nil {
			fmt.Fprintf(cfg.Log, "tunn.sh: skill: %v\n", err)
		}
	}

	verb := "connected to"
	if *connected || srv.everConnected.Load() {
		verb = "reconnected to"
	}
	srv.everConnected.Store(true)
	*connected = true
	detail := strings.Join(labels(), ", ")
	if cfg.Shell != "" {
		detail += "  shell: " + cfg.Shell
	}
	fmt.Fprintf(cfg.Log, "✔ %s %s as %s  %s\n", verb, w.Room, w.Name, detail)

	if upgradeAvailable(cfg, w.Build) {
		cfg.sshFallback = fallback
		cfg.downloadURL = w.DownloadURL
		srv.upgradeOnWelcome(cfg, w.Build)
	} else if isUpgradeLeft(cfg, w.Build) {
		fmt.Fprintf(cfg.Log, "tunn.sh: server advertises (%s…), the build this node just left; keeping the current build\n", sumPrefix(w.Build))
	}

	fatal := make(chan error, 1)
	go func() {
		for {
			m, err := ctrl.Recv()
			if err != nil {
				return
			}
			switch m.Type {
			case proto.TypeKeys:
				srv.agents.setLiveCounts(m.LiveCounts)
				srv.setKeys(m.AuthorizedKeys)
			case proto.TypeError:
				fatal <- &FatalError{m.Error}
				sess.Close()
				return
			}
		}
	}()

	for {
		st, err := sess.AcceptStream()
		if err != nil {
			select {
			case f := <-fatal:
				return f
			case <-time.After(50 * time.Millisecond):
			}
			return err
		}
		go srv.serveStream(st)
	}
}

// defaultSelfBuild is the sha256 of the running tunn binary. The server puts
// the sha256 of the client it serves in the welcome; when they differ this node
// replaces itself. Read-only; tests override Config.hooks.selfBuild instead.
var defaultSelfBuild = sync.OnceValue(func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	sum, err := selfupdate.FileSHA256(exe)
	if err != nil {
		return ""
	}
	return sum
})

// eligible reports whether the running executable is the update-managed binary
// at <cache>/tunn (the install path `connect` links to): the resolved executable
// path equals it and the entry is not a symlink. A dev, test or package-managed
// binary is therefore never clobbered. TUNN_SYNC=false (as `tunn _sync` uses)
// disables self-upgrade entirely. Mirrors internal/dial.sync's eligibility
// check so both ends agree on who may replace the cached client.
func eligible(cfg Config) bool {
	return selfupdate.Eligible(cfg.CacheDir, cfg.hooks.executable())
}

// clientBuild returns the hello's ClientBuild describing the binary this node
// is running: release version and VCS commit from buildinfo, and binary sha256
// from the selfBuild hook.
func clientBuild(cfg Config) *proto.ClientBuild {
	return &proto.ClientBuild{
		Version: strings.TrimSpace(buildinfo.Version),
		Commit:  buildinfo.Commit(),
		SHA256:  cfg.hooks.build(),
	}
}

// upgradeAvailable reports whether this process should replace itself with the
// client the server serves: only when we are the update-managed $cache/tunn
// binary — so any official install (systemd, launchd, the detached fallback,
// Docker CMD, --foreground) upgrades uniformly, while dev/test/package binaries
// are left alone — only when the server names a different build, and never when
// it names the build this node just left (isUpgradeLeft).
func upgradeAvailable(cfg Config, build string) bool {
	p, _ := prefs.Load(cfg.DataDir)
	return p.AutoUpdate && build != "" && build != cfg.hooks.build() && eligible(cfg) && !isUpgradeLeft(cfg, build)
}

// upgradeLeftPath records the build this node last upgraded away from, so it
// can refuse an advert that names it again. It lives in the state dir, not in
// memory: the record has to outlive the exec it describes, because the new
// process image has no memory of the build it just left.
func upgradeLeftPath(state string) string { return filepath.Join(state, "upgrade.left") }

// recordUpgradeLeft records build as the build this node is leaving. Best
// effort: a failed write only costs the guard on the next connect, never the
// upgrade itself.
func recordUpgradeLeft(state, build string) {
	if state == "" || build == "" {
		return
	}
	tmp := upgradeLeftPath(state) + ".tmp"
	if err := os.WriteFile(tmp, []byte(build+"\n"), 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, upgradeLeftPath(state))
}

// upgradeLeft returns the build this node last left, or "" when none is
// recorded (a fresh install, or a state dir that was cleared).
func upgradeLeft(state string) string {
	if state == "" {
		return ""
	}
	b, err := os.ReadFile(upgradeLeftPath(state))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// isUpgradeLeft reports whether build is the build this node just left. With
// only shas and no version order, a fleet that advertises two builds at once —
// a rolling deploy running under the node, or a node bouncing between edges on
// different images — would otherwise make it re-exec on every connect, dropping
// the relay and every live session each time. Refusing the build it just left
// ends that ping-pong: the node settles on the newer build instead of following
// the fleet back to the older one. A deliberate roll-back therefore needs an
// explicit `connect` re-run (or clearing $state/upgrade.left); that is the cost
// of not letting an advert drop the relay in a loop.
func isUpgradeLeft(cfg Config, build string) bool {
	return build != "" && build != cfg.hooks.build() && upgradeLeft(cfg.StateDir) == build
}

// upgradeOnWelcome acts on a welcome advertising a newer client build. When the
// node is quiet (no session with a live transport that carried traffic within
// quietWindow) it installs the build at once; when it is busy it arms the build
// and starts the quiet-watch ticker (startQuietWatch) so upgradeIfIdle installs
// it once every active session ends or falls quiet — without waiting for the
// next relay disconnect, which may be weeks away.
//
// The build is armed BEFORE the busy check, so a session that opens between the
// check and the re-exec still leaves it pending: the abort inside upgrade()
// skips the re-exec rather than dropping a live session mid-flight, and starts
// the quiet-watch ticker so the armed build is retried once the node is quiet.
func (s *innerServer) upgradeOnWelcome(cfg Config, build string) {
	s.mu.Lock()
	s.pendingBuild, s.pendingCfg = build, cfg
	if s.upgrading {
		s.mu.Unlock()
		return
	}
	s.upgrading = true
	s.mu.Unlock()

	if n, last := s.busySessions(); n > 0 {
		s.mu.Lock()
		s.upgrading = false
		s.mu.Unlock()
		s.logf("upgrade deferred: %d session(s) busy (quiet in %s)", n, s.quietIn(last))
		// If the last session ended while s.upgrading was temporarily held,
		// untrackConn's upgradeIfIdle skipped; re-check now. Then keep
		// re-checking on a short ticker while the build stays armed.
		s.upgradeIfIdle()
		s.startQuietWatch()
		return
	}
	s.logf("the server serves a newer client (%s…); upgrading (quiet for %s)", sumPrefix(build), s.quietFor())
	err := upgrade(s.upgradeCtx(), cfg, build, func() bool { return !s.idle() })
	s.mu.Lock()
	s.upgrading = false
	s.mu.Unlock()
	if errors.Is(err, errUpgradeAborted) {
		s.startQuietWatch()
		return
	}
	if err != nil {
		s.logf("upgrade: %v; will retry on the next connect", err)
	}
	// Reaching here means the exec did not replace this process: the build is
	// still armed, so the next session teardown or connect retries it.
}

// children is the daemon's table of started-but-not-yet-reaped child processes.
//
// It exists for one reason: selfUpgrade re-execs this process image in place
// (same pid). A child still running at that moment would lose the only
// *exec.Cmd that could ever wait on it — the new image has no handle for it —
// so when it exits it stays a zombie child of this pid for the rest of the
// daemon's life. That is the `[ssh] <defunct>` the supervised node accumulates,
// one per upgrade. reapChildren drains this table right before the exec.
var children struct {
	mu   sync.Mutex
	list []*trackedChild
}

// trackedChild is a started child process whose Wait has not yet reaped it.
// done is closed once it has been, releasing a reapChildren waiting on it.
type trackedChild struct {
	cmd  *exec.Cmd
	done chan struct{}
}

// trackChild records a started cmd so reapChildren can reap it before a
// self-upgrade re-exec. Every spawn site must pair it with untrackChild once it
// has Wait()ed the child.
func trackChild(cmd *exec.Cmd) {
	tc := &trackedChild{cmd: cmd, done: make(chan struct{})}
	children.mu.Lock()
	children.list = append(children.list, tc)
	children.mu.Unlock()
}

// untrackChild marks a tracked child reaped: it is removed from the table and
// any reapChildren blocked on it is released. It is a no-op for an untracked
// cmd, so a spawn site that may or may not wait (a cancelled web command) can
// call it unconditionally.
func untrackChild(cmd *exec.Cmd) {
	children.mu.Lock()
	for i, tc := range children.list {
		if tc.cmd == cmd {
			children.list = append(children.list[:i], children.list[i+1:]...)
			children.mu.Unlock()
			close(tc.done)
			return
		}
	}
	children.mu.Unlock()
}

// reapChildren kills every outstanding child and waits for its reaper, so none
// of them survives the self-upgrade re-exec as an unreaped zombie of the new
// image. Killing is the right call: the upgrade runs only when the node is idle
// (innerServer.idle), so there is no live session to preserve, and a child that
// outlived the exec would die of its closed descriptors anyway — it just would
// never be waited on.
func reapChildren(timeout time.Duration) {
	children.mu.Lock()
	live := append([]*trackedChild(nil), children.list...)
	children.mu.Unlock()
	for _, tc := range live {
		if p := tc.cmd.Process; p != nil {
			_ = p.Kill()
		}
		select {
		case <-tc.done:
		case <-time.After(timeout):
		}
	}
}

// errUpgradeAborted reports that an upgrade was cancelled after the download
// because the node stopped being idle — a session opened while the download was
// in flight — so the re-exec was skipped and the live session is not replaced
// mid-flight. $cache/tunn has already been updated by then; only the running
// process keeps its old image.
var errUpgradeAborted = errors.New("upgrade aborted: node became busy")

// selfUpgrade downloads the client the server serves, verifies and atomically
// replaces $cache/tunn, then re-execs the new binary in place (same PID). Unlike
// a service-manager restart, syscall.Exec works under systemd, launchd, a
// detached Setsid launcher, and as container PID 1 alike. On success it never
// returns; any return is a failure to replace, and the node keeps running on the
// old build until its next connect.
func selfUpgrade(cfg Config, build string) error {
	return upgrade(context.Background(), cfg, build, nil)
}

// upgrade downloads the client the server serves, verifies and atomically
// replaces $cache/tunn, then re-execs the new binary in place (same PID). It is
// selfUpgrade with an optional abort check: when abort is non-nil and reports
// true after the download and right before the re-exec, upgrade returns
// errUpgradeAborted instead of replacing the process image, so a session that
// opened during the download is not dropped. The download is not repeated — only
// the re-exec is skipped.
func upgrade(ctx context.Context, cfg Config, build string, abort func() bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := cfg.hooks.download()(ctx, cfg, build); err != nil {
		return err
	}
	if abort != nil && abort() {
		return errUpgradeAborted
	}
	// Record the build being left before the exec: the new image cannot know
	// it, and upgradeAvailable uses it to refuse a return to it.
	recordUpgradeLeft(cfg.StateDir, cfg.hooks.build())
	// Reap the daemon's children before replacing the image: none of them
	// survives the exec (it closes their descriptors), and a child the new image
	// has no *exec.Cmd for would stay an unreaped zombie of this pid forever.
	cfg.hooks.reap()(5 * time.Second)
	// Refresh the persisted launch contract from the same spec the installer
	// writes, so the image that comes back is running the verb its own on-disk
	// unit names. Best effort: the node must upgrade even when the unit cannot be
	// rewritten.
	bin := filepath.Join(cfg.CacheDir, "tunn")
	spec := daemonSpec(cfg, bin)
	refreshInstall(cfg, spec)
	return cfg.hooks.exec()(bin, spec.Argv, os.Environ())
}

// replaceClientFile atomically renames src over dst, delegating to
// selfupdate.ReplaceFileWith so tests can inject rename errors via hooks.
func replaceClientFile(h *nodeHooks, src, dst string) error {
	return selfupdate.ReplaceFileWith(src, dst, h.rename())
}

func downloadCommand(cfg Config) []string {
	bin := "ssh"
	if len(cfg.SSH) > 0 {
		bin = cfg.SSH[0]
	}
	fallback := cfg.sshFallback || (cfg.hooks.ssh443Policy(cfg.DataDir) == "always" && ssh443Applies(cfg))
	return append([]string{bin}, sshDialArgs(cfg, fallback,
		[]string{"-o", "ConnectTimeout=10", "-o", "BatchMode=yes"},
		[]string{"download", runtime.GOOS + "/" + runtime.GOARCH},
	)...)
}

// downloadSelf fetches the client binary (over HTTPS when cfg.downloadURL is
// set, else via `ssh <server> download <platform>`) into a unique temp file in
// cfg.CacheDir, verifies its sha256 equals want, chmods it 0755, runs the
// `tmp version` pre-flight check, and only then replaces <cache>/tunn. On any
// failure it removes the temp file and leaves the existing binary untouched.
func downloadSelf(ctx context.Context, cfg Config, want string) error {
	dlCfg := selfupdate.DownloadConfig{
		CacheDir:  cfg.CacheDir,
		WantSHA:   want,
		Preflight: cfg.hooks.preflight(),
		Replace: func(src, dst string) error {
			return replaceClientFile(cfg.hooks, src, dst)
		},
	}
	if cfg.downloadURL != "" {
		dlCfg.URL = cfg.downloadURL
	} else {
		dlCfg.Command = downloadCommand(cfg)
	}
	return selfupdate.Download(ctx, dlCfg)
}

// advertisedStreams is the stream-kind set a node puts in its hello: the base
// kinds it always serves (StreamSSHResume only when resume is enabled; the
// diagnostic stream always), plus the in-room peer-relay capability when its
// direct listener is up and it has not opted out (--peer-relay=false). A node
// without the capability is never picked as R. Resume is advertised exactly when
// enableResume ran, so the punch's PunchResp.Resume and this set agree.
func advertisedStreams(direct *directLink, noRelay, resume bool) []string {
	streams := []string{proto.StreamSSH}
	if resume {
		streams = append(streams, proto.StreamSSHResume)
	}
	streams = append(streams, proto.StreamPunch, proto.StreamDiag)
	if direct != nil && !noRelay {
		streams = append(streams, proto.StreamRelay)
	}
	return streams
}

// sumPrefix shortens a sha256 for a log line.
func sumPrefix(sum string) string {
	if len(sum) > 12 {
		return sum[:12]
	}
	return sum
}

// shQuote single-quotes s for /bin/sh.
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
