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
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/listener"
	"tunn.sh/pkg/ext"
)

// PersistMode selects how InstallDaemon registers the node on Windows.
// PersistAuto (default, zero-UAC) inspects isElevated(): when elevated it
// installs a boot-triggered S4U scheduled task; when not elevated it installs
// a session-level LogonTrigger task and logs an elevation hint.
// PersistSystem requires an elevated token and never silently downgrades.
// PersistSession forces a session-level logon task even when elevated.
type PersistMode string

const (
	PersistAuto    PersistMode = ""
	PersistSystem  PersistMode = "system"
	PersistSession PersistMode = "session"
)

// WelcomeInfo carries non-secret metadata from a relay TypeWelcome for
// supervisor hooks such as pre-0.1 extension auto-upgrade.
type WelcomeInfo struct {
	DownloadURL string
	SSHFallback bool
	IsIdle      func() bool
}

// Config configures a node.
type Config struct {
	Server    string      // tunn.sh address: "host" or "host:port"
	SSH       []string    // ssh command prefix, e.g. ["ssh", "-i", "key"]
	CacheDir  string      // ~/.cache/tunn.sh — regenerable (the self-updated binary)
	StateDir  string      // ~/.local/state/tunn.sh — runtime state (daemon pid/log/status); deletable
	DataDir   string      // ~/.local/share/tunn.sh — durable user data (host key); "" = unset
	ConfigDir string      // ~/.config/tunn.sh — user configuration (NOTES.md); "" = unset
	Shell     string      // command for plain interactive logins ("" = login shell)
	Persist   PersistMode // Windows persistence mode (auto / system / session)
	Log       io.Writer

	// StunPrimary and StunSecondary configure the rung-2 STUN gather (the
	// node's srflx mapping and symmetric-NAT check). Empty derives defaults:
	// primary = the relay host at :3478 (or "off" for a loopback relay),
	// secondary = stun.cloudflare.com:3478. "off" disables WAN STUN. The
	// env vars TUNN_STUN / TUNN_STUN_SECONDARY override them.
	StunPrimary   string
	StunSecondary string

	// NoRelay opts a node out of serving as an in-room peer relay R (and exit
	// node): it omits StreamRelay from its hello so the server never picks it
	// as R or advertises it as a relay/exit candidate. The node still
	// advertises StreamPunch and accepts StreamRelay with Role "target" so
	// callers can reach it via AMP or an in-room peer relay. Set by
	// `tunn connect --peer-relay=false` / TUNN_PEER_RELAY=0.
	NoRelay bool

	// NoMDNS opts a node out of mDNS LAN peer advertising/discovery. Set by
	// `tunn connect --mdns=false` / `tunn _daemon --mdns=false` / TUNN_MDNS=0.
	NoMDNS bool

	// DirectPort pins the node's unified direct UDP socket (STUN, punching,
	// QUIC) to a fixed port (1-65535). Zero (the default) binds an ephemeral
	// port. When non-zero, a bind failure is fatal so the node does not
	// silently fall back to a random port. Set by --direct-port / TUNN_DIRECT_PORT.
	DirectPort int

	// ExitServer optionally injects a configured *exit.Server (nil uses default
	// production settings). Used by tests; production leaves it nil.
	ExitServer *exit.Server

	// Room and NodeName optionally seed the node's room and name before the
	// first relay welcome (overridden when welcome arrives; fallback: TUNN_ROOM
	// and TUNN_NODE), so mDNS LAN discovery and off-relay direct links work
	// even if the relay is unreachable at startup.
	Room     string
	NodeName string

	// OnDirectListener, when non-nil, is invoked once after the node's direct
	// listener (and its session-resume manager) is constructed.
	OnDirectListener func(*listener.Listener)

	// SignalOpener, when non-nil, is attached to the live relay yamux session
	// whenever the server's TypeWelcome advertises SignalStream, and detached
	// when the session ends. This lets a host (e.g. the unified local daemon's
	// SignalMux) open StreamSignal streams over the node's existing uplink.
	SignalOpener *SignalOpener

	// LiveState, when non-nil, is attached to the running node's in-memory
	// status writer and inner SSH server so the host (e.g. the unified local
	// daemon supervisor) serves live /v1/status (including inbound_sessions
	// and stats) without re-reading daemon.json and shares live PTY session
	// tracking with the unified daemon status API.
	LiveState *LiveState

	// ExtHost, when non-nil, is the shared extension host serving /ext/* over
	// SSH direct-streamlocal and POST /_shell passthrough.
	ExtHost *ext.Host

	// Uplink, when non-nil, is the shared opaque Presence/Push uplink hub
	// mounted on local daemon.sock (/v1/presence/{key}, /v1/push).
	Uplink *UplinkHub

	// SkipDaemonLock tells Run that the caller (the unified local daemon
	// supervisor) already holds the $state/daemon.pid single-instance flock and
	// Windows stop-event watcher for the process lifetime, so Run must not
	// acquire or release daemon.pid itself.
	SkipDaemonLock bool

	// BusyCheck, when non-nil, is consulted during self-upgrade idle checks.
	// Returning true defers self-upgrade (e.g. while the unified daemon's Device
	// subsystem has active Exit or proxy sessions).
	BusyCheck func() bool

	// OnWelcome, when non-nil, is invoked after a non-foreground TypeWelcome
	// handshake completes (used by the daemon supervisor for pre-0.1 extension
	// auto-upgrade via manifest-ext.json).
	OnWelcome func(WelcomeInfo)

	// OnSessionIdle, when non-nil, is invoked whenever an inbound session ends
	// and innerServer transitions to idle, waking deferred extension upgrades.
	OnSessionIdle func()

	// OnUpgradeReady, when non-nil, delegates process-wide self-upgrade handoff
	// (subsystem teardown, OS service unit refresh, and execve / Windows
	// relaunch) to the caller (e.g. the unified daemon supervisor).
	//
	// Invoked after download, SHA-256 verification, preflight, atomic binary
	// swap ($cache/tunn), the post-download idle check, and upgrade.left
	// recording. When set, internal/node does not call reapChildren,
	// refreshInstall, or execSelf directly.
	//
	// Callers must NOT block waiting for Run to exit inside OnUpgradeReady
	// (which runs on an async upgrade goroutine); record
	// the pending binary and cancel Run's context so the caller completes
	// teardown before replacing the process image.
	OnUpgradeReady func(bin string) error

	// NoSSHIdentity is an in-memory hint (e.g. from enrollment) telling
	// InstallSSHConfig that this node is Restricted and should omit
	// IdentityFile from ~/.ssh/config.d/tunn.conf so ~/.ssh/config and
	// ssh-agent / Secretive handle authentication. Not persisted in prefs.json.
	NoSSHIdentity bool

	// HasLocalDevice is an in-memory hint (e.g. from local Device self-enrollment or
	// prefs.Device.Enabled) that this machine is also a room Device so
	// `Host <relay>` stays free of IdentityFile even when Restricted is off
	// and `Host *.tunn` pins isolated <DataDir>/host_ed25519. Not persisted
	// in prefs.json.
	HasLocalDevice bool

	// Foreground marks ephemeral foreground runs (`tunn connect -f`), which
	// skip live ~/.ssh/config.d/tunn.conf control-stream syncing, persistent
	// prefs mutations, and automatic self-upgrade.
	Foreground bool

	// ForceRestart instructs InstallDaemon to restart an existing installed
	// service even when the rendered unit/plist/task XML is byte-identical on
	// disk (e.g. when the cached binary was replaced in place at the same path).
	ForceRestart bool

	// EnsureRunning instructs InstallDaemon to ensure the daemon is running
	// even when the rendered unit/plist/task XML is byte-identical on disk.
	// When no daemon currently holds $state/daemon.pid, InstallDaemon starts
	// the service synchronously without KeepUnchanged skipping, a detached
	// restart delay, or a session-drop warning. When a daemon still holds
	// $state/daemon.pid (e.g. a legacy pre-unified daemon without daemon.sock),
	// InstallDaemon preserves the detached restart with warning.
	EnsureRunning bool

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
	connectOnce       func(context.Context, Config, *innerServer, *listener.Listener, *bool, bool) error
	subscribeNetmon   func(context.Context) (<-chan netmon.Change, func())
	netmonPingTimeout time.Duration
	dialRelay         func(context.Context, sshresolve.RelayDialOptions) (*ssh.Client, bool, error)
	ssh443Mode        func() string
	selfBuild         func() string
	execPath          func() (string, error)
	execSelf          func(string, []string, []string) error
	downloadClient    func(context.Context, Config, string) error
	preflightCheck    func(context.Context, string) error
	renameFile        func(string, string) error
	reapChildren      func(time.Duration)
	notePollInterval  time.Duration
}

func (h *nodeHooks) backoff() time.Duration {
	if h != nil && h.initialBackoff > 0 {
		return h.initialBackoff
	}
	return defaultInitialBackoff
}

func (h *nodeHooks) connect() func(context.Context, Config, *innerServer, *listener.Listener, *bool, bool) error {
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

func (h *nodeHooks) dial() func(context.Context, sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
	if h != nil && h.dialRelay != nil {
		return h.dialRelay
	}
	return sshresolve.DialRelaySSH
}

func (h *nodeHooks) ssh443Policy(dataDir string) string {
	if h != nil && h.ssh443Mode != nil {
		return h.ssh443Mode()
	}
	return ssh443.SSH443ModeForDir(dataDir)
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
	return defaultExecSelf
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

func (h *nodeHooks) notePoll() time.Duration {
	if h != nil && h.notePollInterval > 0 {
		return h.notePollInterval
	}
	return defaultNotePollInterval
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
	cfg.Log = syncLogWriter(cfg.Log)
	if !cfg.SkipDaemonLock {
		lock, err := lockDaemon(cfg.StateDir)
		if err != nil {
			return err
		}
		defer lock.release()
		var stopEventWatch func()
		ctx, stopEventWatch = watchStopEvent(ctx, cfg.StateDir)
		defer stopEventWatch()
	}
	if err := CheckIdentity(cfg); err != nil {
		return &FatalError{Msg: err.Error()}
	}
	// Live runtime state: once we hold the lock we own $state/daemon.json and
	// remove it on a clean exit, so a stopped daemon leaves no stale file for
	// Status to misread (it reads the file only while the flock is held).
	status := newStatusWriter(cfg.StateDir)
	defer status.remove()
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
	srv.stateDir = cfg.StateDir
	srv.cacheDir = cfg.CacheDir
	srv.extHost = cfg.ExtHost
	if cfg.Uplink != nil {
		srv.uplink = cfg.Uplink
	} else {
		srv.uplink = NewUplinkHub()
	}
	srv.uplink.SetHostPriv(hostKey)
	srv.uplink.SetExtHost(cfg.ExtHost)
	srv.uplink.SetLog(cfg.Log)
	srv.busyCheck = cfg.BusyCheck
	srv.onSessionIdle = cfg.OnSessionIdle
	srv.selfLive.attach(srv, status)
	if cfg.LiveState != nil {
		cfg.LiveState.attach(srv, status)
		defer cfg.LiveState.detach(srv)
	}

	// Bind the direct listener (and session-resume manager) once for the
	// process lifetime, before dialing the relay, so the candidate port is
	// known at hello time and a caller's direct or resumed session survives a
	// relay reconnect. With DirectPort == 0, a UDP/QUIC bind failure is
	// non-fatal and returns a relay-only listener (Port() == 0,
	// Candidates() == nil) so central-relay ServeResume and revocation still
	// operate; with a fixed DirectPort > 0, a bind failure aborts startup.
	stunPrimary := cfg.StunPrimary
	if stunPrimary == "" {
		stunPrimary = os.Getenv("TUNN_STUN")
	}
	stunSecondary := cfg.StunSecondary
	if stunSecondary == "" {
		stunSecondary = os.Getenv("TUNN_STUN_SECONDARY")
	}
	direct, err := listener.New(listener.Config{
		HostKey:          hostKey,
		Port:             cfg.DirectPort,
		StunPrimary:      stunPrimary,
		StunSecondary:    stunSecondary,
		RelayHost:        RelayHost(cfg.Server),
		Advertise:        os.Getenv("TUNN_DIRECT_ADVERTISE"),
		DisablePeerRelay: cfg.NoRelay,
		DisableExit:      cfg.NoRelay,
		DisableMDNS:      cfg.NoMDNS || !env.Bool("TUNN_MDNS", true),
		ResumeGraceTTL:   parseResumeGraceTTL(),
		NetMonitor:       netmonAdapter{sub: cfg.hooks.netmon()},
		Log:              cfg.Log,
		OnStream:         func(_ context.Context, c net.Conn) { srv.serveConn(c) },
		OnDiagStream:     func(_ context.Context, c net.Conn) { srv.serveDiag(c) },
		ExitHandler:      srv.exitHandler(cfg.ExitServer),
		OnStatus: func(natClass string, port int, candCount int) {
			status.updateDirect(natClass, port, candCount)
		},
		OnUpdate: func() { srv.publishCandidates() },
	})
	if err != nil {
		return err
	}
	initRoom := strings.TrimSpace(cfg.Room)
	if initRoom == "" {
		initRoom = strings.TrimSpace(os.Getenv("TUNN_ROOM"))
	}
	initName := strings.TrimSpace(cfg.NodeName)
	if initName == "" {
		initName = strings.TrimSpace(os.Getenv("TUNN_NODE"))
	}
	if initRoom != "" {
		srv.setRoom(initRoom)
	}
	if initRoom != "" || initName != "" {
		srv.uplink.SetRoom(initRoom, initName)
	}
	if initRoom != "" || initName != "" {
		direct.SetRoom(initRoom, initName)
	}
	srv.direct = direct
	defer direct.Close()
	if cfg.OnDirectListener != nil {
		cfg.OnDirectListener(direct)
	}
	go direct.Start(ctx)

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
	// useFallback starts set when the policy forces :443; in auto mode the
	// uplink uses Happy Eyeballs (:22 250ms head start racing :443), and any
	// direct failure before handshake also retries over :443 immediately without
	// sleeping. The last working transport is preserved across non-roam
	// reconnects (edge deploys / blips) and only re-armed to re-probe :22 on a
	// genuine netmon change.
	useFallback, triedFallback := resetSSH443(cfg)
	lastWorkingFallback := false
	for {
		start := time.Now()
		attemptConnected := false
		srv.lastConnectedFallback.Store(useFallback)
		err := cfg.hooks.connect()(ctx, cfg, srv, direct, &attemptConnected, useFallback)
		if attemptConnected {
			everConnected = true
			lastWorkingFallback = srv.lastConnectedFallback.Load()
			if lastWorkingFallback {
				useFallback = true
				triedFallback = true
			}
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
			lastWorkingFallback = false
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
		ok, netChanged := waitReconnect(ctx, cfg.Log, &changes, &backoff, initBackoff)
		if !ok {
			return nil
		}
		if netChanged {
			// Genuine network roam (wake or interface switch): re-arm
			// :22 -> :443 probing so moving back to an open network recovers :22.
			lastWorkingFallback = false
			useFallback, triedFallback = resetSSH443(cfg)
		} else if lastWorkingFallback && ssh443Applies(cfg) && cfg.hooks.ssh443Policy(cfg.DataDir) == "auto" {
			// Non-roam reconnect (e.g. edge deploy or transient blip): preserve
			// the last working :443 transport so we do not regress to probing :22.
			useFallback, triedFallback = true, true
		} else {
			useFallback, triedFallback = resetSSH443(cfg)
		}
	}
}

// ssh443Applies reports whether the :443 fallback is usable for this relay.
func ssh443Applies(cfg Config) bool {
	if cfg.hooks.ssh443Policy(cfg.DataDir) == "off" {
		return false
	}
	_, ok := ssh443.SSH443URL(cfg.Server)
	return ok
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

func waitReconnect(ctx context.Context, log io.Writer, changes *<-chan netmon.Change, backoff *time.Duration, initBackoff time.Duration) (ok bool, netChanged bool) {
	timer := time.NewTimer(jitterBackoff(*backoff))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return false, false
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
			return true, true
		case <-timer.C:
			*backoff = min(*backoff*2, 30*time.Second)
			return true, false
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

// CheckIdentity verifies that the SSH identity key stock ssh would use for
// cfg.Server is usable unattended (unencrypted or loaded in ssh-agent).
func CheckIdentity(cfg Config) error {
	if useHostKeyActive(cfg) {
		return nil
	}
	host, port := ssh443.SplitRelay(cfg.Server)
	if host == "" {
		return nil
	}
	return ssh443.CheckIdentityWithOptions(
		context.Background(),
		sshresolve.ResolveIdentity(cfg.SSH, host, port),
		ssh443.CallerSignerOptions{
			Relay: cfg.Server,
			SSH:   cfg.SSH,
		},
	)
}

// RelayHost is the relay's ssh host (no port) from a "host[:port]" server
// address.
func RelayHost(server string) string {
	host, _ := ssh443.SplitRelay(server)
	return host
}

// netmonAdapter adapts a netmon subscribe function to link.NetMonitor for
// listener.Config.
type netmonAdapter struct {
	sub func(context.Context) (<-chan netmon.Change, func())
}

func (a netmonAdapter) Subscribe(ctx context.Context) (<-chan link.NetChange, func()) {
	if a.sub == nil {
		return nil, nil
	}
	return a.sub(ctx)
}

func (a netmonAdapter) Fingerprint() string { return "" }

// parseResumeGraceTTL reads TUNN_RESUME_GRACE_TTL (returning 0 when unset or
// invalid so listener uses its default).
func parseResumeGraceTTL() time.Duration {
	if raw := strings.TrimSpace(os.Getenv("TUNN_RESUME_GRACE_TTL")); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return 0
}

// syncWriter serializes concurrent Write calls to an io.Writer so callers that
// pass an unsynchronized writer (such as *bytes.Buffer) remain data-race-free
// when background goroutines (async self-upgrade, control-stream reader,
// watchTunnel) log to cfg.Log concurrently.
type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func syncLogWriter(w io.Writer) io.Writer {
	if w == nil || w == io.Discard {
		return w
	}
	switch w.(type) {
	case *syncWriter, *RotatingLog:
		return w
	default:
		return &syncWriter{w: w}
	}
}

// shQuote single-quotes s for /bin/sh.
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
