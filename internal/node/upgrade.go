package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/prefs"
	"tunn.sh/internal/selfupdate"
)

// defaultQuietWindow is how long an inner SSH session may go silent before it
// stops blocking a deferred self-upgrade.
const defaultQuietWindow = 2 * time.Minute

// defaultQuietCheck is how often an armed-but-deferred upgrade re-checks
// whether the node has gone quiet. A node that keeps a session open forever
// produces no teardown event, so without this a build armed while busy would
// never be re-examined once the session falls silent.
const defaultQuietCheck = 30 * time.Second

// defaultUpgradeRetryBackoffs is the bounded backoff schedule for retrying a
// failed auto-upgrade attempt (e.g. a transient checksum mismatch or network
// error during a rolling deploy). Each entry is the delay before the next
// attempt; len(defaultUpgradeRetryBackoffs) is the maximum number of retries.
var defaultUpgradeRetryBackoffs = []time.Duration{
	30 * time.Second,
	2 * time.Minute,
	5 * time.Minute,
}

func (s *innerServer) activeUpgradeRetryBackoffs() []time.Duration {
	if s.upgradeRetryBackoffs != nil {
		return s.upgradeRetryBackoffs
	}
	return defaultUpgradeRetryBackoffs
}

// idle reports whether the node is quiet: no inner SSH connection is actively
// in use and no resumable session is. A session is busy only while it has a
// live transport and has carried traffic within quietWindow; a session with no
// transport (a detached resumable session) or one that has been silent for the
// whole window is not busy. Self-upgrade re-execs only when idle, so a session
// is never replaced mid-keystroke.
func (s *innerServer) idle() bool {
	n, _ := s.busySessions()
	return n == 0
}

// busySessions reports how many sessions currently block a deferred
// self-upgrade, plus the most recent time any of them carried traffic (zero
// when none).
func (s *innerServer) busySessions() (int, time.Time) {
	now := time.Now()
	q := s.activeQuietWindow()
	n := 0
	var last time.Time
	s.mu.RLock()
	for _, ac := range s.connActive {
		if ac.resumed {
			continue // a resumed conn is counted through the resume manager
		}
		if t := ac.lastActive(); now.Sub(t) < q {
			n++
			if t.After(last) {
				last = t
			}
		}
	}
	for _, tr := range s.exitInbound {
		n++
		t := tr.updatedAt
		if t.IsZero() {
			t = tr.startedAt
		}
		if t.IsZero() {
			t = now
		}
		if t.After(last) {
			last = t
		}
	}
	busyCheck := s.busyCheck
	s.mu.RUnlock()
	if c, t := s.direct.BusyResumeSessions(q); c > 0 {
		n += c
		if t.After(last) {
			last = t
		}
	}
	if busyCheck != nil && busyCheck() {
		n++
		last = now
	}
	return n, last
}

// activeQuietWindow returns the effective quiet window, defaulting when unset.
func (s *innerServer) activeQuietWindow() time.Duration {
	if s.quietWindow > 0 {
		return s.quietWindow
	}
	return defaultQuietWindow
}

// mostRecentActivity returns the most recent inbound-byte time across every
// tracked inner connection, or the zero time when none.
func (s *innerServer) mostRecentActivity() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var last time.Time
	for _, ac := range s.connActive {
		if t := ac.lastActive(); t.After(last) {
			last = t
		}
	}
	return last
}

// quietFor renders how long the node has been quiet (since the most recent
// activity), for the upgrade log.
func (s *innerServer) quietFor() string {
	last := s.mostRecentActivity()
	if last.IsZero() {
		return "0s"
	}
	d := time.Since(last)
	if d < 0 {
		d = 0
	}
	return roundDur(d)
}

// quietIn renders how long until a busy session falls quiet, for the deferred log.
func (s *innerServer) quietIn(last time.Time) string {
	d := s.activeQuietWindow() - time.Since(last)
	if d < 0 {
		d = 0
	}
	return roundDur(d)
}

// roundDur renders a duration at a readable precision.
func roundDur(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}

// startQuietWatch re-checks an armed-but-deferred upgrade every quietCheck
// until the build clears, a retry backoff takes over, the daemon ctx cancels,
// or the process re-execs. A node that keeps a session open forever produces no
// teardown event, so this is what lets an armed build fire once the session
// finally falls silent.
func (s *innerServer) startQuietWatch() {
	ctx := s.upgradeCtx()
	if ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	interval := s.quietCheck
	if s.quietWatch || interval <= 0 || s.upgradeRetryPending {
		s.mu.Unlock()
		return
	}
	s.quietWatch = true
	s.mu.Unlock()
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				s.mu.Lock()
				s.quietWatch = false
				s.mu.Unlock()
				return
			case <-t.C:
				s.mu.Lock()
				if ctx.Err() != nil || s.pendingBuild == "" || s.upgradeRetryPending {
					s.quietWatch = false
					s.mu.Unlock()
					return
				}
				s.mu.Unlock()
				s.upgradeIfIdle()
			}
		}
	}()
}

// upgradeIfIdle installs a deferred upgrade once the node has gone idle. It is
// called after every session teardown (untrackConn, a revoked key's close), so
// a build the server advertised while the node was busy is installed
// the moment the last session ends, instead of waiting for the next relay
// reconnect (which may be weeks away).
//
// It never runs while s.mu is held: idle() takes s.mu itself, and the download
// must not block a handshake or a session teardown. The upgrade runs in its own
// goroutine and re-checks idle() after the download, before re-execing, so a
// session that opened during the download is not replaced mid-flight — the
// build stays armed and that session's own end retries it.
func (s *innerServer) upgradeIfIdle() {
	s.tryUpgradeIfIdle()
}

// tryUpgradeIfIdle attempts to start a deferred upgrade for the armed build.
// It reports busy=true when a build is armed and eligible to run now but the
// node currently has active sessions.
func (s *innerServer) tryUpgradeIfIdle() (busy bool) {
	s.mu.Lock()
	build, cfg := s.pendingBuild, s.pendingCfg
	if build == "" || s.upgrading || s.upgradeRetryPending {
		s.mu.Unlock()
		return false
	}
	s.upgrading = true
	s.mu.Unlock()

	if !s.idle() {
		// still busy: leave the build armed; the quiet-watch ticker or the
		// next teardown retries it.
		s.mu.Lock()
		s.upgrading = false
		s.mu.Unlock()
		return true
	}
	s.logf("the server serves a newer client (%s…); upgrading (quiet for %s)", sumPrefix(build), s.quietFor())
	go s.runUpgrade(cfg, build)
	return false
}

// upgradeCtx returns the daemon lifecycle context, or context.Background() in
// bare unit tests where s.ctx is nil.
func (s *innerServer) upgradeCtx() context.Context {
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

// cancelUpgradeRetryLocked cancels any scheduled retry timer goroutine and
// clears the pending retry flag. Caller must hold s.mu.
func (s *innerServer) cancelUpgradeRetryLocked() {
	s.upgradeRetryGen++
	s.upgradeRetryPending = false
	if s.upgradeRetryStop != nil {
		s.upgradeRetryStop()
		s.upgradeRetryStop = nil
	}
}

// scheduleUpgradeRetryLocked arms an asynchronous backoff timer for build.
// When it fires, the node either starts the retry immediately (if idle) or
// hands off to startQuietWatch (if busy). Caller must hold s.mu.
func (s *innerServer) scheduleUpgradeRetryLocked(parentCtx context.Context, build string, delay time.Duration) {
	s.cancelUpgradeRetryLocked()
	gen := s.upgradeRetryGen
	retryCtx, cancel := context.WithCancel(parentCtx)
	s.upgradeRetryStop = cancel
	s.upgradeRetryPending = true

	go func() {
		defer cancel()
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-retryCtx.Done():
			s.mu.Lock()
			if s.upgradeRetryGen == gen {
				s.upgradeRetryPending = false
				s.upgradeRetryStop = nil
			}
			s.mu.Unlock()
			return
		case <-timer.C:
		}

		s.mu.Lock()
		if s.upgradeRetryGen != gen || parentCtx.Err() != nil || s.pendingBuild != build {
			if s.upgradeRetryGen == gen {
				s.upgradeRetryPending = false
				s.upgradeRetryStop = nil
			}
			s.mu.Unlock()
			return
		}
		s.upgradeRetryPending = false
		s.upgradeRetryStop = nil
		s.mu.Unlock()

		if s.tryUpgradeIfIdle() {
			s.startQuietWatch()
			// Re-check once in case the busy session ended concurrently.
			s.upgradeIfIdle()
		}
	}()
}

// finishUpgradeAttempt unifies post-attempt handling across both the immediate
// (upgradeOnWelcome) and deferred (runUpgrade) upgrade paths.
//
// On errUpgradeAborted the build stays armed without consuming a retry attempt
// and quiet-watch is started so an open session that later falls quiet retries
// it. On other errors, if the armed build still matches and attempts remain, a
// bounded asynchronous backoff retry is scheduled; once retries are exhausted
// pendingBuild is cleared and the node waits for the next connect.
func (s *innerServer) finishUpgradeAttempt(build string, err error) {
	ctx := s.upgradeCtx()

	s.mu.Lock()
	s.upgrading = false

	if errors.Is(err, errUpgradeAborted) {
		// The build stays armed and does not count as a download failure.
		startQuiet := s.pendingBuild != "" && ctx.Err() == nil
		s.mu.Unlock()
		if startQuiet {
			s.startQuietWatch()
		}
		return
	}

	// A newer welcome superseded pendingBuild while this attempt was in flight:
	// leave the newer build intact and start it instead of retrying the old one.
	if s.pendingBuild != build {
		startNew := s.pendingBuild != "" && !s.upgradeRetryPending && ctx.Err() == nil
		s.mu.Unlock()
		if startNew {
			if s.tryUpgradeIfIdle() {
				s.startQuietWatch()
				s.upgradeIfIdle()
			}
		}
		return
	}

	if err == nil {
		s.cancelUpgradeRetryLocked()
		s.upgradeRetryAttempts = 0
		s.pendingBuild, s.pendingCfg = "", Config{}
		s.mu.Unlock()
		return
	}

	if ctx.Err() != nil {
		s.cancelUpgradeRetryLocked()
		s.mu.Unlock()
		return
	}

	backoffs := s.activeUpgradeRetryBackoffs()
	if s.upgradeRetryAttempts >= len(backoffs) {
		s.cancelUpgradeRetryLocked()
		s.upgradeRetryAttempts = 0
		s.pendingBuild, s.pendingCfg = "", Config{}
		s.logf("upgrade: %v; retries exhausted, will retry on the next connect", err)
		s.mu.Unlock()
		return
	}

	delay := backoffs[s.upgradeRetryAttempts]
	s.upgradeRetryAttempts++
	s.logf("upgrade: %v; retrying in %s (attempt %d/%d)", err, roundDur(delay), s.upgradeRetryAttempts, len(backoffs))
	s.scheduleUpgradeRetryLocked(ctx, build, delay)
	s.mu.Unlock()
}

// runUpgrade downloads and installs build, then re-execs — unless a session
// opened while the download was in flight, in which case the re-exec is skipped
// and the build stays armed for the next teardown. On other failures it
// schedules a bounded backoff retry via finishUpgradeAttempt.
func (s *innerServer) runUpgrade(cfg Config, build string) {
	err := upgrade(s.upgradeCtx(), cfg, build, func() bool { return !s.idle() })
	s.finishUpgradeAttempt(build, err)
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
// disables self-upgrade entirely. Mirrors internal/clientsync's eligibility
// check so both ends agree on who may replace the cached client.
func eligible(cfg Config) bool {
	return selfupdate.Eligible(cfg.CacheDir, cfg.hooks.executable())
}

// upgradeAvailable reports whether this process should replace itself with the
// client the server serves: never in foreground mode (`tunn connect -f`,
// Docker CMD, or ephemeral CI OIDC runners), only when auto-update is enabled
// in prefs, only when we are the update-managed $cache/tunn binary (leaving
// dev/test/package binaries alone), only when the server names a different
// build, and never when it names the build this node just left (isUpgradeLeft).
func upgradeAvailable(cfg Config, build string) bool {
	if cfg.Foreground {
		return false
	}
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
	recordUpgradeLeftWithLog(nil, state, build)
}

func recordUpgradeLeftWithLog(log io.Writer, state, build string) {
	if state == "" || build == "" {
		return
	}
	tmp := upgradeLeftPath(state) + ".tmp"
	if err := os.WriteFile(tmp, []byte(build+"\n"), 0o600); err != nil {
		if log != nil {
			fmt.Fprintf(log, "tunn.sh: recording upgrade.left: %v\n", err)
		}
		return
	}
	if err := os.Rename(tmp, upgradeLeftPath(state)); err != nil {
		if log != nil {
			fmt.Fprintf(log, "tunn.sh: recording upgrade.left: %v\n", err)
		}
		_ = os.Remove(tmp)
	}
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
	s.cancelUpgradeRetryLocked()
	s.upgradeRetryAttempts = 0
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
	s.finishUpgradeAttempt(build, err)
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
		_ = killProcessGroup(tc.cmd)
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
	if err := ctx.Err(); err != nil {
		return err
	}
	// Record the build being left before the exec: the new image cannot know
	// it, and upgradeAvailable uses it to refuse a return to it.
	recordUpgradeLeftWithLog(cfg.Log, cfg.StateDir, cfg.hooks.build())
	bin := filepath.Join(cfg.CacheDir, selfupdate.BinaryNameFor(goos))
	if cfg.OnUpgradeReady != nil {
		return cfg.OnUpgradeReady(bin)
	}
	// Fallback for standalone callers without a supervisor handoff: reap tracked
	// children, refresh the persisted launch unit, and exec in place.
	cfg.hooks.reap()(5 * time.Second)
	spec := daemonSpec(cfg, bin)
	refreshInstall(cfg, spec)
	return cfg.hooks.exec()(bin, spec.Argv, upgradeEnv(os.Environ(), cfg.DirectPort))
}

// ReapChildren kills and reaps any outstanding child processes tracked by
// internal/node (relay ssh, PTY/exec children) up to timeout. Called by the
// unified daemon supervisor after subsystem teardown and before ExecSelf.
func ReapChildren(timeout time.Duration) {
	reapChildren(timeout)
}

// UpgradeEnv reconciles base with directPort for self-upgrade re-exec: pins
// TUNN_DIRECT_PORT when directPort > 0 and strips any inherited
// TUNN_DIRECT_PORT when directPort == 0.
func UpgradeEnv(base []string, directPort int) []string {
	return upgradeEnv(base, directPort)
}

// ExecSelf replaces the current daemon process with argv0/argv/envv using the
// platform mechanism (syscall.Exec on Unix; Task Scheduler / detached relaunch
// on Windows).
func ExecSelf(argv0 string, argv []string, envv []string) error {
	return defaultExecSelf(argv0, argv, envv)
}

// upgradeEnv reconciles the inherited process environment for the self-upgrade
// re-exec with cfg.DirectPort. daemonArgs omits --direct-port so the new image
// reads TUNN_DIRECT_PORT from its environment: pin it to directPort when > 0,
// and strip any inherited TUNN_DIRECT_PORT when directPort == 0 so a
// `--direct-port 0` override is preserved across upgrades.
func upgradeEnv(base []string, directPort int) []string {
	env := make([]string, 0, len(base)+1)
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, "TUNN_DIRECT_PORT") {
			continue
		}
		env = append(env, kv)
	}
	if directPort > 0 {
		env = append(env, fmt.Sprintf("TUNN_DIRECT_PORT=%d", directPort))
	}
	return env
}

// replaceClientFile atomically renames src over dst, delegating to
// selfupdate.ReplaceFileWith so tests can inject rename errors via hooks.
func replaceClientFile(h *nodeHooks, src, dst string) error {
	return selfupdate.ReplaceFileWith(src, dst, h.rename())
}

type sshDownloadStream struct {
	r      io.Reader
	client *ssh.Client
	sess   *ssh.Session
	stderr *bytes.Buffer
	stop   func() bool
	eof    atomic.Bool
	once   sync.Once
	err    error
}

func (s *sshDownloadStream) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if errors.Is(err, io.EOF) {
		s.eof.Store(true)
	}
	return n, err
}

func (s *sshDownloadStream) Close() error {
	s.once.Do(func() {
		hitEOF := s.eof.Load()
		if !hitEOF {
			_ = s.sess.Close()
			_ = s.client.Close()
		}
		waitErr := s.sess.Wait()
		_ = s.sess.Close()
		_ = s.client.Close()
		s.stop()
		if waitErr != nil && hitEOF {
			if msg := strings.TrimSpace(s.stderr.String()); msg != "" {
				s.err = fmt.Errorf("%v: %s", waitErr, msg)
			} else {
				s.err = waitErr
			}
		}
	})
	return s.err
}

func downloadSelfStream(ctx context.Context, cfg Config) (io.ReadCloser, error) {
	var hostSigner ssh.Signer
	if useHostKeyActive(cfg) {
		priv, err := loadOrCreateHostKey(cfg.DataDir)
		if err != nil {
			return nil, fmt.Errorf("download host key: %w", err)
		}
		sg, err := ssh.NewSignerFromKey(priv)
		if err != nil {
			return nil, fmt.Errorf("download host key signer: %w", err)
		}
		hostSigner = sg
	}
	fallback := cfg.sshFallback || (cfg.hooks.ssh443Policy(cfg.DataDir) == "always" && ssh443Applies(cfg))
	dialOpts := nodeRelayDialOptions(cfg, hostSigner, fallback, 10*time.Second, false)
	client, _, err := cfg.hooks.dial()(ctx, dialOpts)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() {
		_ = client.Close()
	})
	sess, err := client.NewSession()
	if err != nil {
		stop()
		_ = client.Close()
		return nil, err
	}
	var stderr bytes.Buffer
	sess.Stderr = &stderr
	stdout, err := sess.StdoutPipe()
	if err != nil {
		stop()
		_ = sess.Close()
		_ = client.Close()
		return nil, err
	}
	if err := sess.Start("download " + runtime.GOOS + "/" + runtime.GOARCH); err != nil {
		stop()
		_ = sess.Close()
		_ = client.Close()
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("%w: %s", err, msg)
		}
		return nil, err
	}
	return &sshDownloadStream{
		r:      stdout,
		client: client,
		sess:   sess,
		stderr: &stderr,
		stop:   stop,
	}, nil
}

// downloadSelf fetches the client binary (over HTTPS when cfg.downloadURL is
// set, else in-process over SSH `download <platform>` via DialRelaySSH) into a
// unique temp file in cfg.CacheDir, verifies its sha256 equals want, chmods it
// 0755, runs the `tmp version` pre-flight check, and only then replaces
// <cache>/tunn. On any failure it removes the temp file and leaves the existing
// binary untouched.
func downloadSelf(ctx context.Context, cfg Config, want string) error {
	dlCfg := selfupdate.DownloadConfig{
		CacheDir:  cfg.CacheDir,
		WantSHA:   want,
		Preflight: cfg.hooks.preflight(),
		Replace: func(src, dst string) error {
			return replaceClientFile(cfg.hooks, src, dst)
		},
		Log: cfg.Log,
	}
	if cfg.downloadURL != "" {
		dlCfg.URL = cfg.downloadURL
	} else {
		dlCfg.DownloadStream = func(dctx context.Context) (io.ReadCloser, error) {
			return downloadSelfStream(dctx, cfg)
		}
	}
	return selfupdate.Download(ctx, dlCfg)
}

// sumPrefix shortens a sha256 for a log line.
func sumPrefix(sum string) string {
	if len(sum) > 12 {
		return sum[:12]
	}
	return sum
}
