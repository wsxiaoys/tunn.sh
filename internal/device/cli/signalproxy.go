package cli

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/flock"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/x/link"
)

// This file implements the persistent multiplexed signaling path that removes
// the per-call `fork(ssh) + CHANNEL_OPEN + exec` overhead from `tunn dial`'s
// resolve / punch / relay calls.
//
// Two halves live here:
//
//   - the caller half (signalRequest), used by sshCLI.Resolve / StartPunch /
//     Relay: it dials $runtimeDir/signal-<identity-hash>.sock and, when no proxy
//     is warm, spawns a detached `tunn _signal` under
//     $runtimeDir/signal-<identity-hash>.lock, then issues one NDJSON SignalReq
//     and reads its SignalResp.
//   - the proxy half (RunSignalProxy, serveSignalMux), run as `tunn _signal`: it
//     listens on the Unix socket immediately, keeps one `ssh -T <relay> signal`
//     child open, and multiplexes every local caller's requests onto that one
//     stream, remapping local ids onto upstream ids and routing responses back by
//     id. On upstream EOF, per-request failure or an idle timeout it fails
//     in-flight requests with proto.SignalUnavailable, removes the socket and
//     exits, so the next call transparently respawns a fresh stream.
//
// The hash is the *identity key* (signalKey): the relay plus the ssh command
// prefix, $HOME and the agent socket — the inputs that decide which principal
// the upstream `ssh <relay> signal` authenticates as. One authenticated stream
// must never be shared by two identities of the same uid, so the socket and its
// lock are named by that key, not by the relay alone.
//
// Upgrade note: a client of this build computes a name that includes the
// identity, so it never dials the legacy relay-only socket a still-running proxy
// from an older build is listening on; that proxy is simply unreferenced, and it
// idles out (SignalIdleDefault) or exits on upstream EOF. Nothing unlinks the
// legacy name on purpose — it may still be serving an older client, and once
// unreferenced it is harmless.

const (
	// SignalIdleDefault is how long an idle signal proxy stays up before it
	// exits and removes its socket. TUNN_SIGNAL_IDLE overrides it.
	SignalIdleDefault = 4 * time.Hour
	// signalSpawnWait bounds how long a caller waits for a freshly spawned
	// proxy's socket to become dialable.
	signalSpawnWait = 3 * time.Second
	// signalRequestTimeout bounds one request against the proxy when the caller
	// context carries no tighter deadline (aligned with link.PunchTimeout).
	signalRequestTimeout = link.PunchTimeout
	// defaultSignalReconnectDelay is the backoff between upstream reconnect
	// attempts of a persistent proxy. It is deliberately unhurried: a
	// persistent upstream that cannot authenticate would otherwise respawn ssh
	// in a tight loop.
	defaultSignalReconnectDelay = 5 * time.Second
	// signalOpRetire is a local-only op handled by the `tunn _signal` proxy
	// (never forwarded to the relay). It asks the proxy to tear down if it was
	// started before the cutoff carried in signalRetireReq.
	signalOpRetire = "retire"
	// signalRetireTimeout bounds the best-effort local Unix socket IPC for
	// signalClient.retire so RetireStalePool never stalls.
	signalRetireTimeout = 250 * time.Millisecond
)

// signalRetireReq is the JSON payload for the local-only signalOpRetire op.
type signalRetireReq struct {
	Before time.Time `json:"before"`
}

// signalRetireResp is the JSON payload returned by signalOpRetire.
type signalRetireResp struct {
	Retired bool `json:"retired"`
}

// ── paths ───────────────────────────────────────────────────────────────────

// signalSSHCmd is the ssh command prefix the upstream `ssh <relay> signal` runs
// with: $TUNN_SSH when set, else ["ssh"]. The caller passes it and `tunn
// _signal` re-derives it from the same environment, so both halves key on the
// same argv.
func signalSSHCmd() []string {
	if f := strings.Fields(os.Getenv("TUNN_SSH")); len(f) > 0 {
		return f
	}
	return []string{"ssh"}
}

// signalIdentity is the canonical descriptor of the authenticated principal the
// upstream `ssh <relay> signal` will run as: the relay, the ssh command prefix
// (which carries an explicit -i / -F / -o), $HOME (which anchors ~/.ssh/config
// and the default identity files) and the ssh-agent socket. A warm proxy is an
// *authenticated* stream — every op funnelled onto it is performed as the
// principal it was spawned with — so the socket must be keyed on all of these,
// not on the relay alone. $HOME is what makes the resolved IdentityFiles part of
// the key without shelling out to `ssh -G` (itself ambient, and a subprocess per
// op): OpenSSH resolves its config and default keys relative to $HOME, and any
// explicit identity override rides in the argv prefix.
func envHome() string {
	if home := os.Getenv("HOME"); home != "" {
		return home
	}
	return os.Getenv("USERPROFILE")
}

func formatSignalIdentity(relay string, sshCmd []string, home, agentSock string) string {
	var b strings.Builder
	b.WriteString("relay\x00")
	b.WriteString(relay)
	b.WriteString("\nssh")
	for _, a := range sshCmd {
		b.WriteString("\x00")
		b.WriteString(a)
	}
	b.WriteString("\nhome\x00")
	b.WriteString(home)
	b.WriteString("\nagent\x00")
	b.WriteString(agentSock)
	return b.String()
}

const winDefaultSSHAgentPipe = `\\.\pipe\openssh-ssh-agent`

// normalizeAgentSock canonicalizes SSH_AUTH_SOCK for the signal identity key.
// On Windows, Win32-OpenSSH injects SSH_AUTH_SOCK=\\.\pipe\openssh-ssh-agent
// into ProxyCommand children, while PowerShell / cmd runs with SSH_AUTH_SOCK=""
// and still talks to that same default Windows OpenSSH agent pipe. Treating the
// default pipe as "" on Windows ensures both environments compute the same
// signalKey and share one warm `_signal` proxy.
func normalizeAgentSock(goos, sock string) string {
	if goos == "windows" && strings.EqualFold(sock, winDefaultSSHAgentPipe) {
		return ""
	}
	return sock
}

func signalIdentity(relay string, sshCmd []string) string {
	return formatSignalIdentity(relay, sshCmd, envHome(), normalizeAgentSock(runtime.GOOS, os.Getenv("SSH_AUTH_SOCK")))
}

// signalKey is the stable 16-hex-character key of the authenticated principal a
// relay's warm signal proxy serves, used to name its socket and lock file. Two
// clients of one uid that differ in ssh identity — a second $HOME, a second key
// via TUNN_SSH, a different agent — therefore get different sockets and never
// share one authenticated upstream; the same identity across processes gets the
// same key, so the warm proxy is still reused. (Before this the key was
// hex(sha256(relay)[:8]): the relay alone, so any other identity of the uid
// silently borrowed the first client's authenticated stream.)
func signalKey(relay string) string {
	return (signalClient{}).key(relay)
}

// signalSocketPath is the Unix socket a relay's signal proxy listens on for one
// authenticated principal, inside runtimeDir(). The name changes with the key,
// so a client never dials a proxy keyed to a different identity — including a
// proxy left over from an older binary under the old (relay-only) name.
func signalSocketPath(relay string) string {
	return (signalClient{}).socketPath(relay)
}

// signalLockPath is the spawn lock guarding one authenticated principal's signal
// proxy (keyed exactly as the socket, so two identities never serialize on one
// lock).
func signalLockPath(relay string) string {
	return (signalClient{}).lockPath(relay)
}

// ── caller half ─────────────────────────────────────────────────────────────

// signalClient configures the caller-side signaling path to the local
// `tunn _signal` proxy. Its zero value uses production defaults (runtimeDir(),
// signalSSHCmd(), $HOME/$SSH_AUTH_SOCK, launchSignalProxy, defaultSignalExec);
// tests populate its fields to isolate parallel runs without touching package
// vars or process environment variables.
type signalClient struct {
	runtimeDir string
	sshCmd     []string
	home       string
	hasHome    bool
	agentSock  string
	hasAgent   bool
	goos       string
	spawnFn    func(relay, sock string) error
	execFn     func() (string, error)
}

func (c signalClient) dir() string {
	if c.runtimeDir != "" {
		return c.runtimeDir
	}
	return runtimeDir()
}

func (c signalClient) ensureDir() (string, error) {
	dir := c.dir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

func (c signalClient) identity(relay string) string {
	sshCmd := c.sshCmd
	if len(sshCmd) == 0 {
		sshCmd = signalSSHCmd()
	}
	home := c.home
	if !c.hasHome {
		home = envHome()
	}
	agent := c.agentSock
	if !c.hasAgent {
		agent = os.Getenv("SSH_AUTH_SOCK")
	}
	goos := c.goos
	if goos == "" {
		goos = runtime.GOOS
	}
	return formatSignalIdentity(relay, sshCmd, home, normalizeAgentSock(goos, agent))
}

func (c signalClient) key(relay string) string {
	sum := sha256.Sum256([]byte(c.identity(relay)))
	return hex.EncodeToString(sum[:8])
}

func (c signalClient) socketPath(relay string) string {
	return filepath.Join(c.dir(), "signal-"+c.key(relay)+".sock")
}

func (c signalClient) lockPath(relay string) string {
	return filepath.Join(c.dir(), "signal-"+c.key(relay)+".lock")
}

// defaultSignalExec resolves the executable the caller spawns as `tunn _signal`.
func defaultSignalExec() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if base := filepath.Base(exe); base != "tunn" && !strings.EqualFold(base, "tunn.exe") {
		return "", errors.New("signal: not the tunn client binary")
	}
	return exe, nil
}

// signalPayload marshals an op payload to raw JSON; a nil payload is empty.
func signalPayload(v any) (json.RawMessage, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// signalRequest issues one signaling op to the relay through the local signal
// proxy, spawning the proxy if none is warm. An op that ran returns a
// SignalResp whose OK reflects the application result.
func signalRequest(ctx context.Context, relay, op, target string, payload any) (proto.SignalResp, error) {
	return (signalClient{}).request(ctx, relay, op, target, payload)
}

func (c signalClient) request(ctx context.Context, relay, op, target string, payload any) (proto.SignalResp, error) {
	raw, err := signalPayload(payload)
	if err != nil {
		return proto.SignalResp{}, err
	}
	sock := c.socketPath(relay)
	req := proto.SignalReq{ID: 1, Op: op, Target: target, Payload: raw}
	if resp, err := signalRoundTrip(ctx, sock, req); err == nil {
		return resp, nil
	}
	if err := ctx.Err(); err != nil {
		return proto.SignalResp{}, err
	}
	if err := c.spawn(ctx, relay, sock); err != nil {
		return proto.SignalResp{}, err
	}
	return signalRoundTrip(ctx, sock, req)
}

// signalRoundTrip dials the proxy socket and exchanges one request/response.
func signalRoundTrip(ctx context.Context, sock string, req proto.SignalReq) (proto.SignalResp, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return proto.SignalResp{}, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline := time.Now().Add(signalRequestTimeout)
	if t, ok := ctx.Deadline(); ok && t.Before(deadline) {
		deadline = t
	}
	_ = conn.SetDeadline(deadline)
	if err := proto.WriteSignalReq(conn, req); err != nil {
		if ctx.Err() != nil {
			return proto.SignalResp{}, ctx.Err()
		}
		return proto.SignalResp{}, err
	}
	var resp proto.SignalResp
	if err := proto.ReadSignalResp(conn, &resp); err != nil {
		if ctx.Err() != nil {
			return proto.SignalResp{}, ctx.Err()
		}
		return proto.SignalResp{}, err
	}
	if resp.Error == proto.SignalUnavailable {
		return proto.SignalResp{}, errors.New(proto.SignalUnavailable)
	}
	return resp, nil
}

// retire asks an existing warm signal proxy for relay to tear down if it
// predates before (or unconditionally when before is zero). It never spawns a
// replacement proxy and ignores all errors.
func (c signalClient) retire(relay string, before time.Time) {
	if relay == "" {
		return
	}
	sock := c.socketPath(relay)
	fi, err := os.Stat(sock)
	if err != nil {
		return
	}
	if !before.IsZero() && !fi.ModTime().Before(before) {
		return
	}
	raw, err := signalPayload(signalRetireReq{Before: before})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), signalRetireTimeout)
	defer cancel()
	req := proto.SignalReq{ID: 1, Op: signalOpRetire, Payload: raw}
	resp, err := signalRoundTrip(ctx, sock, req)
	if err != nil || !resp.OK {
		return
	}
	var rresp signalRetireResp
	if err := json.Unmarshal(resp.Payload, &rresp); err != nil || !rresp.Retired {
		return
	}
	// Wait until the retired proxy has actually closed its listener (plain
	// `_signal`) or has been replaced by a fresh socket (persistent
	// supervisor), so the next request cannot race back onto the dying proxy.
	// A fresh socket gets a new inode; if the old one is gone or refuses
	// connections we are done.
	for {
		cur, err := os.Stat(sock)
		if err != nil || !os.SameFile(fi, cur) {
			return
		}
		if !signalDialable(sock) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Millisecond):
		}
	}
}

// WarmSignal ensures the detached signal proxy for relay is running, best
// effort, and returns. It is what `tunn _signal --warm` and the installers call
// so the very first resolve/punch after setup is warm.
func WarmSignal(ctx context.Context, relay string) error {
	return (signalClient{}).warm(ctx, relay)
}

func (c signalClient) warm(ctx context.Context, relay string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	sock := c.socketPath(relay)
	if signalDialable(sock) {
		return nil
	}
	if err := c.spawn(ctx, relay, sock); err != nil {
		return err
	}
	return waitForSignal(ctx, sock)
}

// spawnSignalProxy starts the detached `tunn _signal` proxy for relay if none is
// running.
func spawnSignalProxy(ctx context.Context, relay, sock string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return (signalClient{}).spawn(ctx, relay, sock)
}

// spawn starts the detached `tunn _signal` proxy for relay if none is running.
// It serializes on the spawn lock, re-checks the socket under the lock (a
// concurrent spawner may have won), clears a stale socket file, and launches
// the child in its own session with stdio on /dev/null.
func (c signalClient) spawn(ctx context.Context, relay, sock string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := c.ensureDir(); err != nil {
		return err
	}
	if guard, err := flock.TryLock(c.lockPath(relay), 0o644); err == nil {
		defer guard.Release()
		if signalDialable(sock) {
			return nil
		}
		_ = os.Remove(sock) // a dead proxy can leave the socket file behind
		spawnFn := c.spawnFn
		if spawnFn == nil {
			spawnFn = c.launch
		}
		if err := spawnFn(relay, sock); err != nil {
			return err
		}
	}
	return waitForSignal(ctx, sock)
}

// launch starts the detached proxy child. It does not wait for it.
func (c signalClient) launch(relay, sock string) error {
	execFn := c.execFn
	if execFn == nil {
		execFn = defaultSignalExec
	}
	exe, err := execFn()
	if err != nil {
		return err
	}
	devnull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer devnull.Close()
	cmd := exec.Command(exe, "_signal", "--relay", relay, "--sock", sock)
	cmd.Env = env.SubprocessEnv()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, devnull, devnull
	detachChild(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }() // reap the detached child
	return nil
}

// signalDialable reports whether a signal proxy is listening on sock.
func signalDialable(sock string) bool {
	c, err := net.Dial("unix", sock)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// waitForSignal polls sock until a proxy accepts a connection, ctx is done, or
// the spawn wait elapses.
func waitForSignal(ctx context.Context, sock string) error {
	deadline := time.Now().Add(signalSpawnWait)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if c, err := net.Dial("unix", sock); err == nil {
			_ = c.Close()
			return nil
		} else if time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// ── proxy half (`tunn _signal`) ─────────────────────────────────────────────

// SignalProxyConfig configures the `tunn _signal` proxy.
type SignalProxyConfig struct {
	Relay string        // relay ssh host (or host:port)
	Sock  string        // Unix socket path ("" = signalSocketPath(Relay))
	Idle  time.Duration // idle timeout before the proxy exits (0 = SignalIdleDefault; negative = never idle out)
	SSH   []string      // ssh command prefix (default $TUNN_SSH or ["ssh"])
	Log   io.Writer     // diagnostics ("" = discard)

	// Test seams (zero values fall back to production defaults).
	reconnectDelay  time.Duration
	subscribeNetmon func(context.Context) (<-chan netmon.Change, func())
	runtimeDir      string
	disableSSH443   bool
}

func (cfg SignalProxyConfig) dir() string {
	if cfg.runtimeDir != "" {
		return cfg.runtimeDir
	}
	return runtimeDir()
}

func (cfg SignalProxyConfig) ensureDir() (string, error) {
	dir := cfg.dir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

func (cfg SignalProxyConfig) resolvedSSH() []string {
	if len(cfg.SSH) > 0 {
		return cfg.SSH
	}
	return signalSSHCmd()
}

func (cfg SignalProxyConfig) client() signalClient {
	return signalClient{
		runtimeDir: cfg.runtimeDir,
		sshCmd:     cfg.resolvedSSH(),
	}
}

func (cfg SignalProxyConfig) socketPath() string {
	return cfg.client().socketPath(cfg.Relay)
}

func (cfg SignalProxyConfig) lockPath() string {
	return cfg.client().lockPath(cfg.Relay)
}

func (cfg SignalProxyConfig) effectiveReconnectDelay() time.Duration {
	if cfg.reconnectDelay > 0 {
		return cfg.reconnectDelay
	}
	return defaultSignalReconnectDelay
}

// PersistentSignalIdle is the Idle value a long-lived supervisor (the `tunn
// _up` device daemon) passes: the proxy never idles out, so it stays bound until the
// process exits or its context is cancelled. A plain `tunn _signal` keeps
// SignalIdleDefault.
const PersistentSignalIdle = time.Duration(-1)

// ErrSignalIdle is the reason RunSignalProxy returns when its idle timer fires:
// a clean shutdown, not an error.
var ErrSignalIdle = errors.New("signal: idle timeout")

// ErrSignalNetChanged is the reason RunSignalProxy returns when netmon reports a
// host wake or a network-interface change: the persistent upstream `ssh signal`
// stream is then almost certainly half-open (the laptop slept or moved to a new
// network), so the proxy tears itself down at once instead of handing the next
// request to a dead stream and stalling for signalRequestTimeout. It is a clean
// shutdown, like ErrSignalIdle: callers immediately fall back and the next call
// transparently respawns a fresh proxy.
var ErrSignalNetChanged = errors.New("signal: network changed")

// ErrSignalRetired is the reason RunSignalProxy returns when a local caller
// retires the proxy via signalOpRetire (e.g. after a transport drop or network
// roam). Like ErrSignalNetChanged, it is a clean teardown so the next call
// spawns a fresh proxy and RunSignalProxyPersistent rebuilds immediately.
var ErrSignalRetired = errors.New("signal: retired")

// RunSignalProxy runs the `tunn _signal` proxy: it binds the Unix socket
// immediately (so a caller can connect within milliseconds), starts one
// persistent `ssh -T <relay> signal` child, and multiplexes local callers'
// requests onto it until the child ends or the proxy goes idle. Either way it
// removes its socket and returns, so the next call respawns a fresh stream.
func RunSignalProxy(ctx context.Context, cfg SignalProxyConfig) error {
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	wantSock := cfg.socketPath()
	if cfg.Sock == "" {
		cfg.Sock = wantSock
	} else if cfg.Sock != wantSock {
		// The socket name must encode the identity this proxy acts as; a name
		// that does not would key one principal's authenticated stream to
		// another's name. The caller always passes the name it computed from its
		// own identity, so this only trips on a mismatched --sock. It is the
		// connect-time guard that lets naming be the only line of defence
		// without adding an identity frame to the wire.
		return fmt.Errorf("signal: sock %q is not this identity's socket (%q)", cfg.Sock, wantSock)
	}
	if cfg.Idle == 0 {
		cfg.Idle = SignalIdleDefault
	}
	if _, err := cfg.ensureDir(); err != nil {
		return err
	}
	_ = os.Remove(cfg.Sock)
	ln, err := net.Listen("unix", cfg.Sock)
	if err != nil {
		return err
	}
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	sockInfo, _ := os.Stat(cfg.Sock)
	defer func() {
		guard, err := flock.TryLock(cfg.lockPath(), 0o644)
		if err != nil {
			// Another spawner holds the lock and is replacing the socket.
			return
		}
		defer guard.Release()
		if sockInfo != nil {
			curInfo, err := os.Stat(cfg.Sock)
			if err != nil || !os.SameFile(sockInfo, curInfo) {
				return
			}
		}
		_ = os.Remove(cfg.Sock)
	}()
	if err := os.Chmod(cfg.Sock, 0o600); err != nil {
		ln.Close()
		return err
	}
	cmd, up, err := startSignalUpstream(ctx, cfg)
	if err != nil {
		ln.Close()
		return err
	}
	sub := cfg.subscribeNetmon
	if sub == nil {
		sub = netmon.Subscribe
	}
	changes, unsubNetmon := sub(ctx)
	if unsubNetmon != nil {
		defer unsubNetmon()
	}
	err = serveSignalMux(ctx, ln, up, cfg.Idle, changes)
	// The upstream ssh is our child: reap it (killing it via up.Close if it is
	// still running) so the proxy process exits promptly.
	go func() { _ = cmd.Wait() }()
	return err
}

// RunSignalProxyPersistent runs RunSignalProxy for the process lifetime,
// reconnecting the upstream `ssh <relay> signal` stream after each failure
// until ctx is done. It is what the long-lived `tunn _up` device daemon hosts:
// the socket stays bound across upstream reconnects, so `tunn dial` keeps
// finding a warm `_signal` without the on-demand respawn a plain `tunn _signal`
// relies on. A netmon teardown (ErrSignalNetChanged) rebuilds the upstream
// immediately — it is a deliberate teardown on a host wake or an interface
// switch, and the caller wants a warm socket again at once — while every other
// failure waits reconnectDelay so an unreachable relay cannot spin-loop
// ssh. It never returns a nil error except when ctx is cancelled (the socket is
// then removed by RunSignalProxy's defer).
func RunSignalProxyPersistent(ctx context.Context, cfg SignalProxyConfig) error {
	if cfg.Idle == 0 {
		cfg.Idle = PersistentSignalIdle
	}
	delay := cfg.effectiveReconnectDelay()
	for {
		err := RunSignalProxy(ctx, cfg)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, ErrSignalNetChanged) || errors.Is(err, ErrSignalRetired) {
			// The upstream was torn down on purpose: a host wake, interface
			// switch, or local retire left the persistent stream stale, so the
			// callers want a fresh one right away. Rebuild with no delay
			// instead of leaving the socket cold for reconnectDelay
			// just as the user resumes working. Loop back and let the
			// top-of-loop ctx.Err() check end a cancelled context cleanly.
			if cfg.Log != nil {
				if errors.Is(err, ErrSignalRetired) {
					fmt.Fprintf(cfg.Log, "signal: retired; rebuilding upstream now\n")
				} else {
					fmt.Fprintf(cfg.Log, "signal: network changed; rebuilding upstream now\n")
				}
			}
			continue
		}
		// Any other failure may be a genuinely unreachable relay, so keep the
		// unhurried reconnect delay to avoid respawning ssh in a tight loop.
		if cfg.Log != nil {
			fmt.Fprintf(cfg.Log, "signal: upstream ended (%v); reconnecting in %s\n", err, delay)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// signalUpstream is the read/write half of the persistent `ssh <relay> signal`
// child: the proxy writes SignalReq lines to it and reads SignalResp lines.
type signalUpstream interface {
	io.Reader
	io.Writer
	io.Closer
}

// startSignalUpstream starts the persistent `ssh -T <relay> signal` child and
// returns it with its stdio as the upstream.
func startSignalUpstream(ctx context.Context, cfg SignalProxyConfig) (*exec.Cmd, signalUpstream, error) {
	sshCmd := cfg.resolvedSSH()
	proxyCmd := ""
	if !cfg.disableSSH443 {
		if pc, ok := ssh443Proxy(ctx, cfg.Relay, sshCmd); ok {
			proxyCmd = pc
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	args := signalUpstreamArgs(cfg.Relay, proxyCmd)
	cmd := exec.Command(sshCmd[0], append(append([]string(nil), sshCmd[1:]...), args...)...)
	cmd.Env = env.SubprocessEnv()
	hideWindow(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	errb := &syncBuffer{}
	cmd.Stderr = errb
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	up := &pipeUpstream{r: stdout, w: stdin, errb: errb, kill: func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}}
	return cmd, up, nil
}

// signalUpstreamArgs builds `ssh [opts] <host> signal`. It keeps the connection
// alive with ssh's own keepalives so a dead path surfaces as an upstream EOF
// instead of a silently half-open stream.
func signalUpstreamArgs(relay, proxyCmd string) []string {
	args := []string{
		"-T",
		"-o", "ConnectTimeout=5",
		"-o", "BatchMode=yes",
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=2",
	}
	if proxyCmd != "" {
		args = append(args, "-o", "ProxyCommand="+proxyCmd)
	} else {
		args = append(args, "-o", "ProxyCommand=none")
	}
	host, port := ssh443.SplitRelay(relay)
	if port != "" && port != "22" {
		args = append(args, "-p", port)
	}
	return append(args, host, "signal")
}

// pipeUpstream is the ssh child's stdin/stdout as a signalUpstream. Close kills
// the child (the socket teardown is the caller's job).
type pipeUpstream struct {
	r    io.ReadCloser
	w    io.WriteCloser
	errb *syncBuffer
	kill func()
}

func (u *pipeUpstream) Read(b []byte) (int, error)  { return u.r.Read(b) }
func (u *pipeUpstream) Write(b []byte) (int, error) { return u.w.Write(b) }
func (u *pipeUpstream) Close() error {
	_ = u.w.Close()
	_ = u.r.Close()
	if u.kill != nil {
		u.kill()
	}
	return nil
}

// signalClientConn is one accepted caller connection plus its write lock, so
// concurrent responses for different requests on the same connection never
// interleave bytes.
type signalClientConn struct {
	net.Conn
	wmu sync.Mutex
}

func (c *signalClientConn) writeResp(resp proto.SignalResp) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return proto.WriteSignalResp(c.Conn, resp)
}

// pendingSignal is one in-flight request: the caller connection to answer and
// the caller's local id to rewrite the response to.
type pendingSignal struct {
	conn *signalClientConn
	id   uint64
}

// signalMux multiplexes local caller connections onto one upstream stream.
type signalMux struct {
	ln      net.Listener
	up      signalUpstream
	idle    time.Duration
	started time.Time

	mu        sync.Mutex
	stopped   bool
	conns     map[*signalClientConn]struct{}
	pending   map[uint64]pendingSignal
	nextID    uint64
	idleTimer *time.Timer

	upWriteMu sync.Mutex
	once      sync.Once
	stopErr   error
	done      chan struct{}
}

// serveSignalMux serves ln, multiplexing each accepted connection's requests
// onto up, until the upstream ends, ctx is done, the idle timer fires, or a
// netmon event arrives on changes (a host wake or an interface switch). A nil
// changes disables the network-change teardown. It does not remove any socket
// file.
func serveSignalMux(ctx context.Context, ln net.Listener, up signalUpstream, idle time.Duration, changes <-chan netmon.Change) error {
	if idle == 0 {
		idle = SignalIdleDefault
	}
	p := &signalMux{
		ln:      ln,
		up:      up,
		idle:    idle,
		started: time.Now(),
		conns:   map[*signalClientConn]struct{}{},
		pending: map[uint64]pendingSignal{},
		done:    make(chan struct{}),
	}
	if idle > 0 {
		p.armIdle()
	}
	go p.readLoop()
	go p.acceptLoop()
	select {
	case <-p.done:
	case <-ctx.Done():
		p.stop(ctx.Err())
	case <-changes:
		// A wake or interface switch means the upstream stream is stale:
		// tear down now so in-flight callers fail fast and the next call
		// respawns a fresh proxy.
		p.stop(ErrSignalNetChanged)
	}
	return p.stopErr
}

// armIdle starts the idle timer; the first fire stops the mux.
func (p *signalMux) armIdle() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return
	}
	p.idleTimer = time.AfterFunc(p.idle, func() { p.stop(ErrSignalIdle) })
}

// touch resets the idle timer on activity.
func (p *signalMux) touch() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped || p.idleTimer == nil {
		return
	}
	p.idleTimer.Reset(p.idle)
}

// stop tears the mux down once: it fails in-flight requests, closes every
// connection and the listener and the upstream, and records why.
func (p *signalMux) stop(err error) error {
	p.once.Do(func() {
		p.stopErr = err
		p.mu.Lock()
		p.stopped = true
		if p.idleTimer != nil {
			p.idleTimer.Stop()
			p.idleTimer = nil
		}
		pend := make([]pendingSignal, 0, len(p.pending))
		for _, pr := range p.pending {
			pend = append(pend, pr)
		}
		p.pending = map[uint64]pendingSignal{}
		conns := make([]*signalClientConn, 0, len(p.conns))
		for c := range p.conns {
			conns = append(conns, c)
		}
		p.conns = map[*signalClientConn]struct{}{}
		p.mu.Unlock()

		_ = p.up.Close()
		_ = p.ln.Close()
		for _, pr := range pend {
			_ = pr.conn.writeResp(proto.SignalResp{ID: pr.id, Error: proto.SignalUnavailable})
		}
		for _, c := range conns {
			_ = c.Close()
		}
		close(p.done)
	})
	return p.stopErr
}

// readLoop reads upstream responses and routes them to their callers until the
// upstream ends.
func (p *signalMux) readLoop() {
	for {
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(p.up, &resp); err != nil {
			p.stop(fmt.Errorf("signal: upstream ended: %w", err))
			return
		}
		p.dispatch(resp)
	}
}

// dispatch routes one upstream response to its caller, rewriting the id back to
// the caller's local id.
func (p *signalMux) dispatch(resp proto.SignalResp) {
	p.mu.Lock()
	pr, ok := p.pending[resp.ID]
	if ok {
		delete(p.pending, resp.ID)
	}
	p.mu.Unlock()
	if !ok {
		return // response for a request we already failed or never tracked
	}
	resp.ID = pr.id
	_ = pr.conn.writeResp(resp)
	p.touch()
}

// acceptLoop accepts caller connections until the listener closes.
func (p *signalMux) acceptLoop() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			p.stop(fmt.Errorf("signal: accept: %w", err))
			return
		}
		sc := &signalClientConn{Conn: c}
		p.mu.Lock()
		if p.stopped {
			p.mu.Unlock()
			_ = c.Close()
			return
		}
		p.conns[sc] = struct{}{}
		p.mu.Unlock()
		go p.serveConn(sc)
	}
}

// serveConn reads a caller's requests and forwards them upstream, remapping and
// recording each so the response can be routed back.
func (p *signalMux) serveConn(c *signalClientConn) {
	defer func() {
		p.mu.Lock()
		for id, pr := range p.pending {
			if pr.conn == c {
				delete(p.pending, id)
			}
		}
		delete(p.conns, c)
		p.mu.Unlock()
		_ = c.Close()
	}()
	br := bufio.NewReader(c)
	for {
		var req proto.SignalReq
		if err := proto.ReadSignalReq(br, &req); err != nil {
			return
		}
		if req.Op == signalOpRetire {
			var rreq signalRetireReq
			if len(req.Payload) > 0 {
				_ = json.Unmarshal(req.Payload, &rreq)
			}
			stale := p.started.IsZero() || rreq.Before.IsZero() || p.started.Before(rreq.Before)
			payload, _ := json.Marshal(signalRetireResp{Retired: stale})
			_ = c.writeResp(proto.SignalResp{ID: req.ID, OK: true, Payload: payload})
			if stale {
				p.stop(ErrSignalRetired)
				return
			}
			continue
		}
		local := req.ID
		p.mu.Lock()
		if p.stopped {
			p.mu.Unlock()
			_ = c.writeResp(proto.SignalResp{ID: local, Error: proto.SignalUnavailable})
			return
		}
		p.nextID++
		req.ID = p.nextID
		p.pending[req.ID] = pendingSignal{conn: c, id: local}
		p.mu.Unlock()
		if err := p.writeUpstream(req); err != nil {
			p.stop(fmt.Errorf("signal: write upstream: %w", err))
			return
		}
		p.touch()
	}
}

// writeUpstream serializes writes to the shared upstream stdin.
func (p *signalMux) writeUpstream(req proto.SignalReq) error {
	p.upWriteMu.Lock()
	defer p.upWriteMu.Unlock()
	return proto.WriteSignalReq(p.up, req)
}
