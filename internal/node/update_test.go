//go:build unix

package node

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/yamux"
	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/netwin/yamuxcfg"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/usersvc"
)

func TestSelfBuildIsSha256(t *testing.T) {
	t.Parallel()
	sum := defaultSelfBuild()
	if len(sum) != 64 || strings.Trim(sum, "0123456789abcdef") != "" {
		t.Fatalf("defaultSelfBuild() = %q, want 64 hex chars", sum)
	}
}

// Only the update-managed $cache/tunn binary self-upgrades in non-foreground
// mode: a dev, test or package-managed binary outside it is never clobbered,
// foreground runs (`tunn connect -f`, Docker CMD, ephemeral CI runners) opt out
// of self-upgrade, and any managed background install (systemd, launchd,
// detached fallback) upgrades uniformly.
func TestUpgradeAvailable(t *testing.T) {
	t.Setenv("TUNN_SYNC", "")

	cache := filepath.Join(t.TempDir(), "cache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	if resolved, err := filepath.EvalSymlinks(cache); err == nil {
		cache = resolved
	}
	bin := filepath.Join(cache, "tunn")
	if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}

	// A binary outside $cache/tunn must never self-upgrade.
	outsideCfg := Config{
		CacheDir: cache,
		hooks: &nodeHooks{
			selfBuild: func() string { return "aaaa" },
			execPath:  func() (string, error) { return "/usr/bin/tunn", nil },
		},
	}
	if upgradeAvailable(outsideCfg, "bbbb") {
		t.Error("a binary outside $cache/tunn must not self-upgrade")
	}

	// The $cache/tunn binary upgrades when the served build differs.
	managedCfg := Config{
		CacheDir: cache,
		hooks: &nodeHooks{
			selfBuild: func() string { return "aaaa" },
			execPath:  func() (string, error) { return bin, nil },
		},
	}
	if !upgradeAvailable(managedCfg, "bbbb") {
		t.Error("the $cache/tunn binary should upgrade when the served build differs")
	}
	if upgradeAvailable(managedCfg, "aaaa") {
		t.Error("a matching build must not upgrade")
	}
	if upgradeAvailable(managedCfg, "") {
		t.Error("no served build must not upgrade")
	}
	fgCfg := managedCfg
	fgCfg.Foreground = true
	if upgradeAvailable(fgCfg, "bbbb") {
		t.Error("foreground mode (cfg.Foreground=true) must not self-upgrade")
	}
	t.Setenv("TUNN_SYNC", "0")
	if upgradeAvailable(managedCfg, "bbbb") {
		t.Error("TUNN_SYNC must disable self-upgrade")
	}
	t.Setenv("TUNN_SYNC", "1")
	dataDir := t.TempDir()
	managedCfg.DataDir = dataDir
	if err := prefs.Save(dataDir, prefs.Prefs{SSHConfig: true, Skill: true, AutoUpdate: false}); err != nil {
		t.Fatal(err)
	}
	if upgradeAvailable(managedCfg, "bbbb") {
		t.Error("prefs AutoUpdate=false must disable self-upgrade")
	}
}

// upgrade downloads the served build, then re-execs $cache/tunn in place.
func TestSelfUpgradeReExec(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	var gotWant string
	var gotBin string
	var gotArgv []string
	cfg := Config{
		CacheDir: dir,
		Server:   "tunn.sh",
		hooks: &nodeHooks{
			downloadClient: func(_ context.Context, _ Config, want string) error {
				gotWant = want
				return nil
			},
			execSelf: func(bin string, argv, _ []string) error {
				gotBin, gotArgv = bin, argv
				return nil // exec "fails" here, so upgrade returns for the assertions
			},
			reapChildren: func(time.Duration) {},
		},
	}
	if err := upgrade(context.Background(), cfg, "bbbb", nil); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if gotWant != "bbbb" {
		t.Errorf("download want = %q, want %q", gotWant, "bbbb")
	}
	if want := filepath.Join(dir, "tunn"); gotBin != want {
		t.Errorf("exec bin = %q, want %q", gotBin, want)
	}
	if want := daemonSpec(cfg, filepath.Join(dir, "tunn")).Argv; !slices.Equal(gotArgv, want) {
		t.Errorf("exec argv = %v, want %v", gotArgv, want)
	}
}

// upgrade must reconcile TUNN_DIRECT_PORT in the exec environment with
// cfg.DirectPort so neither a --direct-port flag nor a flag-over-env override
// is lost across re-exec.
func TestSelfUpgradeExecEnvDirectPort(t *testing.T) {
	tests := []struct {
		name       string
		parentEnv  string // empty means unset in parent env
		directPort int
		wantVals   []string // expected values for TUNN_DIRECT_PORT entries
	}{
		{
			name:       "fixed port without parent env",
			parentEnv:  "",
			directPort: 31234,
			wantVals:   []string{"31234"},
		},
		{
			name:       "fixed port overrides parent env",
			parentEnv:  "31234",
			directPort: 32000,
			wantVals:   []string{"32000"},
		},
		{
			name:       "zero port clears parent env",
			parentEnv:  "31234",
			directPort: 0,
			wantVals:   nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TUNN_TEST_KEEP", "keep-me")
			t.Setenv("TUNN_DIRECT_PORT", tc.parentEnv)
			if tc.parentEnv == "" {
				if err := os.Unsetenv("TUNN_DIRECT_PORT"); err != nil {
					t.Fatalf("Unsetenv: %v", err)
				}
			}

			h := newDaemonHarness(t, "linux")
			var gotEnv []string
			cfg := Config{
				CacheDir:   h.cache,
				StateDir:   h.state,
				Server:     "tunn.sh",
				DirectPort: tc.directPort,
				Log:        &h.log,
				hooks: &nodeHooks{
					downloadClient: func(context.Context, Config, string) error { return nil },
					execSelf: func(_ string, _ []string, env []string) error {
						gotEnv = env
						return nil
					},
					reapChildren: func(time.Duration) {},
				},
			}
			if err := upgrade(context.Background(), cfg, "bbbb", nil); err != nil {
				t.Fatalf("upgrade: %v", err)
			}
			if gotEnv == nil {
				t.Fatal("execSelf was not called")
			}

			var gotVals []string
			kept := false
			for _, kv := range gotEnv {
				k, v, ok := strings.Cut(kv, "=")
				if !ok {
					continue
				}
				if k == "TUNN_DIRECT_PORT" {
					gotVals = append(gotVals, v)
				}
				if k == "TUNN_TEST_KEEP" && v == "keep-me" {
					kept = true
				}
			}
			if !slices.Equal(gotVals, tc.wantVals) {
				t.Errorf("exec env TUNN_DIRECT_PORT entries = %v, want %v", gotVals, tc.wantVals)
			}
			if !kept {
				t.Errorf("exec env dropped unrelated env var TUNN_TEST_KEEP")
			}
		})
	}
}

// A download failure must not exec: the node keeps running on the old build.
func TestSelfUpgradeDownloadError(t *testing.T) {
	t.Parallel()
	cfg := Config{
		CacheDir: t.TempDir(),
		Server:   "tunn.sh",
		hooks: &nodeHooks{
			downloadClient: func(context.Context, Config, string) error { return os.ErrPermission },
			execSelf: func(string, []string, []string) error {
				t.Error("exec must not run when the download failed")
				return nil
			},
			reapChildren: func(time.Duration) {},
		},
	}
	if err := upgrade(context.Background(), cfg, "bbbb", nil); err == nil {
		t.Fatal("upgrade should report the download failure")
	}
}

// procState is pid's single-letter state from /proc/<pid>/stat ("Z" = zombie),
// or an error when the pid is no longer in the process table.
func procState(pid string) (string, error) {
	b, err := os.ReadFile("/proc/" + pid + "/stat")
	if err != nil {
		return "", err
	}
	s := string(b)
	i := strings.LastIndex(s, ")")
	if i < 0 || i+3 > len(s) {
		return "", fmt.Errorf("malformed stat: %q", s)
	}
	return s[i+2 : i+3], nil
}

// A child still running when the node re-execs itself (upgrade →
// syscall.Exec, same pid) would lose the only *exec.Cmd that could ever wait on
// it, and stay a zombie child of the daemon for the rest of its life — the
// `[ssh] <defunct>` a long-lived supervised node accumulates, one per upgrade.
// upgrade must therefore reap the daemon's children before it execs.
//
// The check has to run in the NEW image: only there can an unreaped child of
// this pid be observed. And it must not run in the process the Go harness
// watches — upgrade really execs, so that process would vanish mid-run and
// the harness would read `ok` off the fresh image that ran this one test,
// masking any failure the package had already reported. So the real re-exec is
// driven in a SUBPROCESS: this test spawns the test binary as a helper, the
// helper runs the real upgrade on itself, and this test asserts the
// helper's exit status — where the post-exec zombie check below fails if the
// reap was skipped.
func TestSelfUpgradeReapsChildrenBeforeExec(t *testing.T) {
	if os.Getenv("TUNN_REAP_PHASE") == "2" {
		// The post-exec image: same pid, and the child started by the previous
		// image is still in this process's child table. It must have been
		// reaped before the exec; a "Z" here is the leak.
		pid := os.Getenv("TUNN_REAP_CHILD_PID")
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		for {
			state, err := procState(pid)
			if err != nil {
				return // gone from the table: reaped before the exec — good
			}
			if state == "Z" {
				t.Fatalf("child pid %s is an unreaped zombie of the re-exec'd daemon; "+
					"upgrade must reap the daemon's children before syscall.Exec", pid)
			}
			select {
			case <-ticker.C:
			case <-timer.C:
				t.Fatalf("child pid %s never exited (state %q); the test needs it to die to observe reaping", pid, state)
			}
		}
	}

	// Not the post-exec image. Either the helper branch (runs the real
	// upgrade on itself) or the outer test (watches the helper's exit).
	if os.Getenv("TUNN_REAP_HELPER") == "1" {
		reapHelper(t)
		return
	}
	// The outer test, in the process the Go harness watches. upgrade really
	// execs, so running it here would replace THIS process mid-run and the
	// harness would read its exit status off a fresh image that ran one test,
	// dropping any failure the package had already reported. Run it in a
	// subprocess instead and assert on that subprocess's exit status.
	cmd := exec.Command(os.Args[0], "-test.run=TestSelfUpgradeReapsChildrenBeforeExec")
	cmd.Env = append(os.Environ(), "TUNN_REAP_HELPER=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("reap helper failed: %v\n%s", err, out)
	}
}

// reapHelper is the subprocess branch of TestSelfUpgradeReapsChildrenBeforeExec.
// It arms a stand-in $cache/tunn that re-runs the test binary in the post-exec
// phase, starts a child that must be reaped, and calls the real upgrade on
// itself — which replaces the helper's image with that stand-in. It never
// returns on success; any return is a failure the outer test reports through
// the helper's exit status.
func reapHelper(t *testing.T) {
	dir := t.TempDir()
	// The re-exec target: a stand-in $cache/tunn that runs this test again in
	// the post-exec phase. upgrade calls the real syscall.Exec on it.
	bin := filepath.Join(dir, "tunn")
	script := "#!/bin/sh\nexec " + shQuote(os.Args[0]) + " -test.run=TestSelfUpgradeReapsChildrenBeforeExec\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// A stand-in for the relay ssh: a child that stays alive past the exec and
	// then exits on its own. Nothing sends it a signal, so only an explicit
	// reap can keep it from becoming a zombie.
	child := exec.Command("/bin/sh", "-c", "sleep 1")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	trackChild(child)
	go func() {
		_ = child.Wait()
		untrackChild(child)
	}()

	t.Setenv("TUNN_REAP_PHASE", "2")
	t.Setenv("TUNN_REAP_CHILD_PID", strconv.Itoa(child.Process.Pid))

	// This replaces the process image — it does not return on success — so the
	// phase-2 assertion runs in the re-exec'd image.
	cfg := Config{
		CacheDir: dir,
		Server:   "tunn.sh",
		hooks: &nodeHooks{
			downloadClient: func(context.Context, Config, string) error { return nil },
		},
	}
	if err := upgrade(context.Background(), cfg, "bbbb", nil); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
}

func TestShQuote(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"ssh":          "'ssh'",
		"a b":          "'a b'",
		"it's":         `'it'\''s'`,
		"/usr/bin/ssh": "'/usr/bin/ssh'",
	} {
		if got := shQuote(in); got != want {
			t.Errorf("shQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

// upgradeProbe stubs the download/exec seams via Config.hooks and records what
// the node asked for, so the deferred-upgrade tests observe the real decision
// path (upgradeOnWelcome → upgradeIfIdle → upgrade) without a network, an exec,
// or mutating package-level state.
type upgradeProbe struct {
	mu        sync.Mutex
	downloads []string
	execs     []string
	// download, when set, runs in place of the real download.
	download func(want string) error
}

func newUpgradeProbe(t *testing.T) *upgradeProbe {
	t.Helper()
	return &upgradeProbe{}
}

func (p *upgradeProbe) config(t *testing.T) Config {
	t.Helper()
	return Config{
		CacheDir: t.TempDir(),
		Server:   "tunn.sh",
		hooks: &nodeHooks{
			downloadClient: func(_ context.Context, _ Config, want string) error {
				p.mu.Lock()
				p.downloads = append(p.downloads, want)
				hook := p.download
				p.mu.Unlock()
				if hook != nil {
					return hook(want)
				}
				return nil
			},
			execSelf: func(bin string, _, _ []string) error {
				p.mu.Lock()
				p.execs = append(p.execs, bin)
				p.mu.Unlock()
				return nil // exec "fails" so the upgrade path returns to the assertions
			},
			reapChildren: func(time.Duration) {},
		},
	}
}

func (p *upgradeProbe) execCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.execs)
}

func (p *upgradeProbe) downloaded() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.downloads...)
}

// server builds a bare inner server with a log sink the tests can read.
func (p *upgradeProbe) server(t *testing.T, log *lockedBuf) *innerServer {
	t.Helper()
	srv := newInnerServer(hostKey(t), "")
	srv.log = log
	return srv
}

// trackBusy marks the server busy with one active inner SSH session and returns
// its connection, so a test can end it again.
func trackBusy(srv *innerServer) *ssh.ServerConn {
	sc := &ssh.ServerConn{}
	srv.mu.Lock()
	srv.sshConns[sc] = "fp"
	srv.connActive[sc] = &sshActivityConn{last: time.Now()}
	srv.mu.Unlock()
	return sc
}

// touchBusy refreshes sc's activity clock as a frame would.
func touchBusy(srv *innerServer, sc *ssh.ServerConn) {
	srv.mu.RLock()
	ac := srv.connActive[sc]
	srv.mu.RUnlock()
	ac.mu.Lock()
	ac.last = time.Now()
	ac.mu.Unlock()
}

// pending returns the build currently armed for a deferred upgrade.
func pending(srv *innerServer) string {
	srv.mu.RLock()
	defer srv.mu.RUnlock()
	return srv.pendingBuild
}

// disarm clears the armed build and waits for the quiet watch to stop, so a
// test that leaves a build armed does not let a leaked ticker (or a later
// teardown) fire an upgrade against the restored seams after it returns.
func disarm(t *testing.T, srv *innerServer) {
	t.Helper()
	srv.mu.Lock()
	srv.cancelUpgradeRetryLocked()
	srv.upgradeRetryAttempts = 0
	srv.pendingBuild, srv.pendingCfg = "", Config{}
	srv.mu.Unlock()
	eventually(t, 5*time.Second, "the quiet watch did not stop after the build cleared", func() bool {
		srv.mu.RLock()
		defer srv.mu.RUnlock()
		return !srv.quietWatch
	})
}

// A welcome that advertises a newer build while a session is live must not
// upgrade at once — that would replace the process image under the session — but
// must remember the build so the upgrade is not lost.
func TestDeferredUpgradeArmsWhileBusyAtWelcome(t *testing.T) {
	t.Parallel()
	p := newUpgradeProbe(t)
	var log lockedBuf
	srv := p.server(t, &log)
	srv.quietCheck = 10 * time.Millisecond
	trackBusy(srv)

	srv.upgradeOnWelcome(p.config(t), "bbbb")

	if n := p.execCount(); n != 0 {
		t.Errorf("exec ran %d times while a session was live; want 0", n)
	}
	if got := p.downloaded(); len(got) != 0 {
		t.Errorf("downloaded %v while a session was live; want none", got)
	}
	if got := pending(srv); got != "bbbb" {
		t.Errorf("pendingBuild = %q, want %q", got, "bbbb")
	}
	if s := log.String(); !strings.Contains(s, "upgrade deferred: 1 session(s) busy") {
		t.Errorf("welcome did not announce the deferred upgrade; log = %q", s)
	}
	disarm(t, srv)
}

// Ending the last session must install the build armed while the node was busy —
// without waiting for the next relay reconnect.
func TestDeferredUpgradeFiresWhenLastSessionEnds(t *testing.T) {
	t.Parallel()
	p := newUpgradeProbe(t)
	var log lockedBuf
	srv := p.server(t, &log)
	sc := trackBusy(srv)

	srv.upgradeOnWelcome(p.config(t), "bbbb")
	srv.untrackConn(sc)

	eventually(t, 5*time.Second, "the deferred upgrade did not re-exec after the last session ended", func() bool { return p.execCount() == 1 })
	if got := p.downloaded(); !slices.Equal(got, []string{"bbbb"}) {
		t.Errorf("downloaded %v, want [bbbb]", got)
	}
	if got := pending(srv); got != "" {
		t.Errorf("pendingBuild = %q after the upgrade fired, want cleared", got)
	}
}

// A session that opens while the download is in flight must not be replaced
// mid-flight: the re-exec is skipped, the build stays armed, and that session's
// own end retries the upgrade.
func TestDeferredUpgradeAbortsWhenSessionOpensDuringDownload(t *testing.T) {
	t.Parallel()
	p := newUpgradeProbe(t)
	var log lockedBuf
	srv := p.server(t, &log)
	sc := trackBusy(srv)

	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	p.download = func(string) error {
		once.Do(func() { close(started); <-release })
		return nil
	}

	srv.upgradeOnWelcome(p.config(t), "bbbb")
	srv.untrackConn(sc) // the only session ends: the upgrade starts
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the deferred upgrade never started its download")
	}

	// A new session opens while the download is in flight.
	sc2 := trackBusy(srv)
	close(release)

	eventually(t, 5*time.Second, "the aborted upgrade never finished", func() bool {
		srv.mu.RLock()
		defer srv.mu.RUnlock()
		return !srv.upgrading
	})
	if n := p.execCount(); n != 0 {
		t.Errorf("exec ran %d times with a session live; want 0", n)
	}
	if got := pending(srv); got != "bbbb" {
		t.Errorf("pendingBuild = %q after the aborted upgrade, want it still armed", got)
	}

	// That session ends → the upgrade is retried and completes.
	srv.untrackConn(sc2)
	eventually(t, 5*time.Second, "the retried upgrade did not re-exec", func() bool { return p.execCount() == 1 })
}

// An idle node starts upgrading immediately on welcome, asynchronously on
// runUpgrade so handshake() never blocks on selfupdate.Download.
func TestUpgradeAtWelcomeWhenIdle(t *testing.T) {
	t.Parallel()
	p := newUpgradeProbe(t)
	var log lockedBuf
	srv := p.server(t, &log)

	srv.upgradeOnWelcome(p.config(t), "bbbb")

	eventually(t, 5*time.Second, "the idle welcome upgrade did not re-exec", func() bool {
		srv.mu.RLock()
		upgrading := srv.upgrading
		srv.mu.RUnlock()
		return p.execCount() == 1 && !upgrading
	})
	if got := p.downloaded(); !slices.Equal(got, []string{"bbbb"}) {
		t.Errorf("downloaded %v, want [bbbb]", got)
	}
	if got := pending(srv); got != "" {
		t.Errorf("pendingBuild = %q after welcome upgrade finished, want cleared", got)
	}
}

// eligibleCache returns a $cache/tunn the update path accepts, plus that cache
// dir, with selfBuild pinned to a fixed running build.
func eligibleCache(t *testing.T) (cache, bin string) {
	t.Helper()
	cache = t.TempDir()
	if resolved, err := filepath.EvalSymlinks(cache); err == nil {
		cache = resolved
	}
	bin = filepath.Join(cache, "tunn")
	if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	return cache, bin
}

// A node must not go back to the build it just left. With only shas and no
// version order, a fleet that advertises two builds at once — a rolling deploy
// running under the node, or a node bouncing between edges on different images
// — would otherwise make it re-exec on every connect, dropping the relay and
// every live session each time.
func TestUpgradeNeverReturnsToTheBuildItLeft(t *testing.T) {
	t.Setenv("TUNN_SYNC", "")

	cache, bin := eligibleCache(t)
	// The node is running "bbbb", which it adopted from "aaaa".
	hooks := &nodeHooks{
		selfBuild: func() string { return "bbbb" },
		execPath:  func() (string, error) { return bin, nil },
	}
	cfg := Config{CacheDir: cache, StateDir: t.TempDir(), hooks: hooks}

	// An unrelated build is adoptable...
	if !upgradeAvailable(cfg, "cccc") {
		t.Fatal("a build the node has not left must be adoptable")
	}
	// ...but after leaving "aaaa", an advert for "aaaa" is refused.
	recordUpgradeLeftWithLog(nil, cfg.StateDir, "aaaa")
	if upgradeAvailable(cfg, "aaaa") {
		t.Error("the node must not upgrade back to the build it just left")
	}
	if !isUpgradeLeft(cfg, "aaaa") {
		t.Error("isUpgradeLeft should report the left build")
	}
	// A different build is still adoptable after the guard.
	if !upgradeAvailable(cfg, "cccc") {
		t.Error("an unrelated build must stay adoptable after the guard")
	}
	if isUpgradeLeft(cfg, "cccc") {
		t.Error("isUpgradeLeft must not fire for a build the node did not leave")
	}
	// No state dir (a test surrogate, or a cleared one) keeps the old behaviour.
	if !upgradeAvailable(Config{CacheDir: cache, StateDir: "", hooks: hooks}, "aaaa") {
		t.Error("without a state dir the guard must not fire")
	}
}

// upgrade records the build it leaves, before the exec, so the guard holds in
// the re-exec'd image — a fresh process has no memory of the build it replaced.
func TestUpgradeRecordsTheBuildItLeaves(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	cfg := Config{
		CacheDir: t.TempDir(),
		StateDir: state,
		Server:   "tunn.sh",
		hooks: &nodeHooks{
			selfBuild:      func() string { return "aaaa" },
			downloadClient: func(context.Context, Config, string) error { return nil },
			execSelf:       func(string, []string, []string) error { return nil },
			reapChildren:   func(time.Duration) {},
		},
	}
	if err := upgrade(context.Background(), cfg, "bbbb", nil); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if got := upgradeLeft(state); got != "aaaa" {
		t.Errorf("recorded left build = %q, want %q", got, "aaaa")
	}
}

// An aborted upgrade (the node became busy during the download) must not record
// the build as left: the node is still running it, so the guard must not later
// refuse a legitimate advert for a different build. Nothing is left behind.
func TestAbortedUpgradeDoesNotRecordLeft(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	cfg := Config{
		CacheDir: t.TempDir(),
		StateDir: state,
		Server:   "tunn.sh",
		hooks: &nodeHooks{
			selfBuild:      func() string { return "aaaa" },
			downloadClient: func(context.Context, Config, string) error { return nil },
		},
	}
	err := upgrade(context.Background(), cfg, "bbbb", func() bool { return true })
	if !errors.Is(err, errUpgradeAborted) {
		t.Fatalf("upgrade err = %v, want errUpgradeAborted", err)
	}
	if got := upgradeLeft(state); got != "" {
		t.Errorf("aborted upgrade recorded %q as left, want nothing", got)
	}
}

// On macOS, renaming a freshly downloaded binary over the running $cache/tunn
// can fail with EPERM (and on some setups EBUSY/ETXTBSY). replaceClientFile
// must fall back to moving dst aside, installing src and dropping the old
// file, leaving dst with the new content and src gone. If the retry rename
// fails it must restore the old binary so dst is never left absent. Non-EPERM
// errors must propagate unchanged without touching dst.
func TestReplaceClientFileFallback(t *testing.T) {
	t.Parallel()
	t.Run("EPERM moves dst aside then installs src", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		src := filepath.Join(dir, "tunn.dl.1234")
		dst := filepath.Join(dir, "tunn")
		if err := os.WriteFile(src, []byte("new-binary"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte("old-binary"), 0o755); err != nil {
			t.Fatal(err)
		}

		var calls int
		hooks := &nodeHooks{
			renameFile: func(oldpath, newpath string) error {
				calls++
				// Simulate macOS EPERM when renaming over the existing running image.
				if newpath == dst {
					if _, err := os.Stat(dst); err == nil {
						return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EPERM}
					}
				}
				return os.Rename(oldpath, newpath)
			},
		}

		if err := replaceClientFile(hooks, src, dst); err != nil {
			t.Fatalf("replaceClientFile: %v", err)
		}
		if calls != 3 {
			t.Errorf("renameFile calls = %d, want 3", calls)
		}
		got, err := os.ReadFile(dst)
		if err != nil {
			t.Fatalf("read dst: %v", err)
		}
		if string(got) != "new-binary" {
			t.Errorf("dst content = %q, want %q", got, "new-binary")
		}
		if _, err := os.Stat(src); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("src still exists after replace: stat err = %v", err)
		}
		if _, err := os.Stat(dst + ".old"); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("dst.old left behind: stat err = %v", err)
		}
	})

	t.Run("double EPERM restores the old binary", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		src := filepath.Join(dir, "tunn.dl.4321")
		dst := filepath.Join(dir, "tunn")
		if err := os.WriteFile(src, []byte("new-binary"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte("old-binary"), 0o755); err != nil {
			t.Fatal(err)
		}

		// The install rename (src->dst) fails EPERM on both the first attempt
		// and the retry, while moving dst aside and restoring it succeed.
		var installs int
		hooks := &nodeHooks{
			renameFile: func(oldpath, newpath string) error {
				if oldpath == src {
					installs++
					if installs <= 2 {
						return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EPERM}
					}
				}
				return os.Rename(oldpath, newpath)
			},
		}

		err := replaceClientFile(hooks, src, dst)
		if !errors.Is(err, syscall.EPERM) {
			t.Fatalf("replaceClientFile err = %v, want EPERM", err)
		}
		got, rerr := os.ReadFile(dst)
		if rerr != nil {
			t.Fatalf("dst was lost after failed retry: %v", rerr)
		}
		if string(got) != "old-binary" {
			t.Errorf("dst content = %q, want %q (old binary must survive)", got, "old-binary")
		}
		if _, err := os.Stat(dst + ".old"); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("dst.old left behind after restore: stat err = %v", err)
		}
	})

	t.Run("other errors propagate without touching dst", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		src := filepath.Join(dir, "tunn.dl.5678")
		dst := filepath.Join(dir, "tunn")
		if err := os.WriteFile(src, []byte("new-binary"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte("old-binary"), 0o755); err != nil {
			t.Fatal(err)
		}

		wantErr := &os.LinkError{Op: "rename", Old: src, New: dst, Err: syscall.EXDEV}
		hooks := &nodeHooks{
			renameFile: func(string, string) error { return wantErr },
		}

		if err := replaceClientFile(hooks, src, dst); !errors.Is(err, syscall.EXDEV) {
			t.Fatalf("replaceClientFile err = %v, want EXDEV", err)
		}
		got, err := os.ReadFile(dst)
		if err != nil {
			t.Fatalf("dst was removed on non-EPERM error: %v", err)
		}
		if string(got) != "old-binary" {
			t.Errorf("dst content = %q, want %q", got, "old-binary")
		}
	})
}

// upgradeOnWelcome and upgradeIfIdle must not run two downloads concurrently:
// while an immediate welcome upgrade is in flight, a session teardown must not
// launch a second overlapping upgrade.
func TestUpgradeOnWelcomeSerializesWithDeferred(t *testing.T) {
	t.Parallel()
	p := newUpgradeProbe(t)
	var log lockedBuf
	srv := p.server(t, &log)

	started, release := make(chan struct{}), make(chan struct{})
	var startOnce sync.Once
	var concurrent atomic.Int32
	var maxConcurrent atomic.Int32
	p.download = func(string) error {
		n := concurrent.Add(1)
		for {
			cur := maxConcurrent.Load()
			if n <= cur || maxConcurrent.CompareAndSwap(cur, n) {
				break
			}
		}
		defer concurrent.Add(-1)
		startOnce.Do(func() { close(started) })
		<-release
		return errors.New("simulated failure")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv.ctx = ctx
	cfg := p.config(t)
	srv.upgradeOnWelcome(cfg, "bbbb")

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("upgradeOnWelcome never started download")
	}

	// Trigger the deferred lane while upgradeOnWelcome is still in flight;
	// upgradeIfIdle checks s.upgrading synchronously under s.mu and returns.
	srv.upgradeIfIdle()
	close(release)

	eventually(t, 5*time.Second, "upgradeOnWelcome never finished", func() bool {
		srv.mu.RLock()
		defer srv.mu.RUnlock()
		return !srv.upgrading
	})
	if got := maxConcurrent.Load(); got != 1 {
		t.Errorf("max concurrent downloads = %d, want 1", got)
	}
	if got := len(p.downloaded()); got != 1 {
		t.Errorf("downloads = %d, want 1", got)
	}
	disarm(t, srv)
}

func TestDeferredUpgradeFiresWhenSessionFallsQuiet(t *testing.T) {
	t.Parallel()
	p := newUpgradeProbe(t)
	var log lockedBuf
	srv := p.server(t, &log)
	srv.quietWindow = 40 * time.Millisecond
	srv.quietCheck = 10 * time.Millisecond
	sc := trackBusy(srv) // active now → busy at welcome

	srv.upgradeOnWelcome(p.config(t), "bbbb")
	if n := p.execCount(); n != 0 {
		t.Fatalf("exec ran %d times while the session was active; want 0", n)
	}
	// No teardown, no new welcome: only the quiet window lapsing and the ticker.
	eventually(t, 5*time.Second, "the deferred upgrade did not fire once the session fell quiet", func() bool { return p.execCount() == 1 })
	if got := pending(srv); got != "" {
		t.Errorf("pendingBuild = %q after the upgrade fired, want cleared", got)
	}
	disarm(t, srv)
	_ = sc
}

func TestDeferredUpgradeStaysArmedWhileSessionActive(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := newUpgradeProbe(t)
		var log lockedBuf
		srv := p.server(t, &log)
		srv.quietWindow = 5 * time.Second
		srv.quietCheck = 10 * time.Millisecond
		sc := trackBusy(srv)

		srv.upgradeOnWelcome(p.config(t), "bbbb")
		for _, refresh := range []bool{false, true} {
			if refresh {
				touchBusy(srv, sc) // a keystroke: refresh the clock
			}
			time.Sleep(80 * time.Millisecond) // many ticks; window not yet lapsed
			synctest.Wait()
			if n := p.execCount(); n != 0 {
				t.Fatalf("exec ran %d times (refresh=%v) while the session was active within the window; want 0", n, refresh)
			}
		}
		if got := pending(srv); got != "bbbb" {
			t.Errorf("pendingBuild = %q, want it still armed", got)
		}
		disarm(t, srv)
	})
}

func TestDeferredUpgradeFiresWithOnlyDetachedResumeSession(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	srv := newInnerServer(hostKey(t), "")
	startNodeListener(t, srv)
	srv.quietCheck = 10 * time.Millisecond
	p := newUpgradeProbe(t)
	var log lockedBuf
	srv.log = &log

	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})
	tr := newResumeTestTransport(srv)
	_ = dialSSHOverResume(t, srv, tr, k, nil)

	// Detach: the transport is cut and cannot reattach.
	tr.setOffline(true)
	tr.cut()
	eventually(t, 5*time.Second, "the detached resume session is still counted busy", func() bool { return srv.idle() })

	srv.upgradeOnWelcome(p.config(t), "bbbb")
	eventually(t, 5*time.Second, "the upgrade did not fire with only a detached resume session", func() bool {
		srv.mu.RLock()
		upgrading := srv.upgrading
		srv.mu.RUnlock()
		return p.execCount() == 1 && !upgrading
	})
	// Clear the armed build so teardown does not start a second upgrade against
	// the restored test seams.
	disarm(t, srv)
}

// A connected resume session carrying only periodic keepalive PING/PONG frames
// (with probe pings far below quietWindow) must still fall quiet and let an
// armed deferred upgrade fire on the ticker — no teardown and no new welcome.
func TestDeferredUpgradeFiresWhenConnectedResumeSessionFallsQuiet(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	srv := newInnerServer(hostKey(t), "")
	startNodeListener(t, srv)
	srv.quietWindow = 400 * time.Millisecond
	srv.quietCheck = 20 * time.Millisecond
	p := newUpgradeProbe(t)
	var log lockedBuf
	srv.log = &log

	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})
	tr := newResumeTestTransport(srv)
	probeCh := make(chan struct{}, 1)
	_ = dialSSHOverResume(t, srv, tr, k, probeCh)

	// Drive periodic resume PING/PONG frames every 40ms (< 400ms quietWindow).
	stopPings := make(chan struct{})
	defer close(stopPings)
	go func() {
		tk := time.NewTicker(40 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stopPings:
				return
			case <-tk.C:
				select {
				case probeCh <- struct{}{}:
				default:
				}
			}
		}
	}()

	// Freshly handshaked session is busy at welcome: upgrade defers and arms.
	srv.upgradeOnWelcome(p.config(t), "bbbb")
	if n := p.execCount(); n != 0 {
		t.Fatalf("exec ran %d times while the resumed session was freshly active; want 0", n)
	}
	if got := pending(srv); got != "bbbb" {
		t.Fatalf("pendingBuild = %q, want %q", got, "bbbb")
	}

	// No teardown, no new welcome, and PINGs arrive every 40ms (< 400ms quietWindow):
	// the session must still become quiet and the ticker must fire the upgrade.
	eventually(t, 5*time.Second, "connected resumed session with periodic PINGs never became quiet", func() bool { return srv.idle() })
	eventually(t, 5*time.Second, "the deferred upgrade did not fire once the connected resumed session fell quiet", func() bool { return p.execCount() == 1 })
	if got := pending(srv); got != "" {
		t.Errorf("pendingBuild = %q after the upgrade fired, want cleared", got)
	}
	disarm(t, srv)
}

// When a welcome-path upgrade starts on an idle node but aborts mid-download
// because a session opened, it must start the quiet-watch ticker so a session
// that stays open and later falls quiet still triggers the armed upgrade.
func TestWelcomeUpgradeAbortedMidDownloadStartsQuietWatch(t *testing.T) {
	t.Parallel()
	p := newUpgradeProbe(t)
	var log lockedBuf
	srv := p.server(t, &log)
	srv.quietWindow = 40 * time.Millisecond
	srv.quietCheck = 10 * time.Millisecond

	aborted := make(chan struct{})
	var once sync.Once
	p.download = func(string) error {
		once.Do(func() {
			trackBusy(srv)
			close(aborted)
		})
		return nil
	}

	srv.upgradeOnWelcome(p.config(t), "bbbb")
	select {
	case <-aborted:
	case <-time.After(5 * time.Second):
		t.Fatal("welcome-path upgrade never started download")
	}
	eventually(t, 5*time.Second, "mid-download abort did not start quiet watch", func() bool {
		srv.mu.RLock()
		defer srv.mu.RUnlock()
		return !srv.upgrading && srv.quietWatch
	})
	if n := p.execCount(); n != 0 {
		t.Fatalf("exec ran %d times after mid-download abort; want 0", n)
	}
	if got := pending(srv); got != "bbbb" {
		t.Fatalf("pendingBuild = %q after mid-download abort, want it still armed", got)
	}

	// No teardown: once the session that aborted the download falls quiet,
	// the quiet-watch ticker started on errUpgradeAborted must fire the upgrade.
	eventually(t, 5*time.Second, "welcome-path aborted upgrade did not fire once the session fell quiet", func() bool {
		srv.mu.RLock()
		upgrading := srv.upgrading
		srv.mu.RUnlock()
		return p.execCount() == 1 && !upgrading
	})
	if got := pending(srv); got != "" {
		t.Errorf("pendingBuild = %q after the upgrade fired, want cleared", got)
	}
	if got := len(p.downloaded()); got != 2 {
		t.Errorf("downloads = %d, want 2 (1 aborted + 1 retried)", got)
	}
	disarm(t, srv)
}

// TestStartQuietWatchStopsOnContextCancel verifies that cancelling srv.ctx
// stops the quiet-watch ticker goroutine promptly, resets s.quietWatch to
// false, leaves pendingBuild armed, and never fires download/exec.
func TestStartQuietWatchStopsOnContextCancel(t *testing.T) {
	t.Parallel()
	p := newUpgradeProbe(t)
	var log lockedBuf
	srv := p.server(t, &log)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv.ctx = ctx
	srv.quietCheck = 10 * time.Millisecond
	trackBusy(srv)

	srv.upgradeOnWelcome(p.config(t), "bbbb")

	srv.mu.Lock()
	watching := srv.quietWatch
	srv.mu.Unlock()
	if !watching {
		t.Fatal("srv.quietWatch = false while session is busy, want true")
	}

	cancel()

	eventually(t, 5*time.Second, "srv.quietWatch remained true after ctx cancel", func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return !srv.quietWatch
	})

	if got := pending(srv); got != "bbbb" {
		t.Fatalf("pendingBuild = %q after ctx cancel, want %q still armed", got, "bbbb")
	}
	if got := p.downloaded(); len(got) != 0 {
		t.Fatalf("unexpected downloads after ctx cancel: %v", got)
	}
	if n := p.execCount(); n != 0 {
		t.Fatalf("unexpected execs after ctx cancel: %d", n)
	}
}

// upgradeRefreshConfig builds a Config wired to h with no-op download/reap and
// a recording execSelf that returns nil so upgrade returns to the test.
func upgradeRefreshConfig(h *daemonHarness, execCalled *bool) Config {
	return Config{
		CacheDir: h.cache,
		StateDir: h.state,
		Server:   "tunn.sh",
		Log:      &h.log,
		hooks: &nodeHooks{
			downloadClient: func(context.Context, Config, string) error { return nil },
			execSelf: func(string, []string, []string) error {
				if execCalled != nil {
					*execCalled = true
				}
				return nil
			},
			reapChildren: func(time.Duration) {},
		},
	}
}

// (a) A byte-identical unit on disk is left alone: no write, zero
// service-manager verbs, and no "refreshed" log line.
func TestSelfUpgradeRefreshUnchangedSystemd(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	var execCalled bool
	cfg := upgradeRefreshConfig(h, &execCalled)
	bin := filepath.Join(h.cache, "tunn")
	want := usersvc.RenderSystemd(daemonSpec(cfg, bin))
	if err := os.MkdirAll(filepath.Dir(h.systemdPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.systemdPath(), []byte(want), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := upgrade(context.Background(), cfg, "bbbb", nil); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if !execCalled {
		t.Fatal("execSelf was not called")
	}
	if len(h.calls) != 0 {
		t.Errorf("unchanged unit must run no service verbs, got %v", h.calls)
	}
	if len(h.detached) != 0 {
		t.Errorf("unchanged unit must run no detached scripts, got %v", h.detached)
	}
	got, err := os.ReadFile(h.systemdPath())
	if err != nil {
		t.Fatalf("read unit: %v", err)
	}
	if string(got) != want {
		t.Errorf("unit bytes changed:\ngot:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(h.logString(), "refreshed") {
		t.Errorf("unchanged unit must not log a refresh, got %q", h.logString())
	}
}

// Prefs-backed node settings (Server, Shell, NoRelay, NoMDNS) are read from
// prefs.json rather than unit argv, so editing them between install and
// self-upgrade must keep the rendered systemd unit and launchd plist identical
// (in particular, never triggering launchd's detached bootout/bootstrap/kickstart).
func TestSelfUpgradeRefreshInvariantAcrossPrefsChanges(t *testing.T) {
	for _, tc := range shellUnitCases {
		t.Run(tc.goos, func(t *testing.T) {
			h := newDaemonHarness(t, tc.goos)
			var execCalled bool
			installCfg := upgradeRefreshConfig(h, &execCalled)
			installCfg.Server = "tunn.sh"
			installCfg.Shell = "hc attach"
			bin := filepath.Join(h.cache, "tunn")

			var seed string
			if tc.goos == "linux" {
				seed = usersvc.RenderSystemd(daemonSpec(installCfg, bin))
			} else {
				seed = usersvc.RenderLaunchd(daemonSpec(installCfg, bin))
			}
			if err := os.MkdirAll(filepath.Dir(tc.path(h)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(tc.path(h), []byte(seed), 0o644); err != nil {
				t.Fatal(err)
			}

			upgradeCfg := installCfg
			upgradeCfg.Server = "relay.example:2222"
			upgradeCfg.Shell = "rex attach"
			upgradeCfg.NoRelay = true
			upgradeCfg.NoMDNS = true

			if err := upgrade(context.Background(), upgradeCfg, "bbbb", nil); err != nil {
				t.Fatalf("upgrade: %v", err)
			}
			if !execCalled {
				t.Fatal("execSelf was not called")
			}
			if len(h.calls) != 0 {
				t.Errorf("invariant unit must run no service verbs, got %v", h.calls)
			}
			if len(h.detached) != 0 {
				t.Errorf("invariant unit must run no detached restart script, got %v", h.detached)
			}
			got, err := os.ReadFile(tc.path(h))
			if err != nil {
				t.Fatalf("read unit: %v", err)
			}
			if string(got) != seed {
				t.Errorf("unit bytes changed after prefs edit:\ngot:\n%s\nwant:\n%s", got, seed)
			}
		})
	}
}

// (b1) + (f) A systemd unit naming the old token is rewritten to match the
// current spec, reloaded with daemon-reload only (never enable or restart),
// and logged with the old and new tokens.
func TestSelfUpgradeRefreshStaleSystemd(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	var execCalled bool
	cfg := upgradeRefreshConfig(h, &execCalled)
	bin := filepath.Join(h.cache, "tunn")
	spec := daemonSpec(cfg, bin)
	staleSpec := spec
	staleSpec.Argv = []string{bin, "daemon", "--relay", "tunn.sh"}
	if err := os.MkdirAll(filepath.Dir(h.systemdPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.systemdPath(), []byte(usersvc.RenderSystemd(staleSpec)), 0o644); err != nil {
		t.Fatal(err)
	}
	prevArgs := os.Args
	os.Args = staleSpec.Argv
	t.Cleanup(func() { os.Args = prevArgs })

	if err := upgrade(context.Background(), cfg, "bbbb", nil); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if !execCalled {
		t.Fatal("execSelf was not called")
	}
	got, err := os.ReadFile(h.systemdPath())
	if err != nil {
		t.Fatalf("read unit: %v", err)
	}
	if want := usersvc.RenderSystemd(spec); string(got) != want {
		t.Errorf("unit not rewritten to current spec:\ngot:\n%s\nwant:\n%s", got, want)
	}
	if want := []string{"systemctl --user daemon-reload"}; !slices.Equal(h.calls, want) {
		t.Errorf("service calls = %v, want %v", h.calls, want)
	}
	if len(h.detached) != 0 {
		t.Errorf("systemd refresh must not schedule a detached script, got %v", h.detached)
	}
	log := h.logString()
	for _, want := range []string{"refreshed", "daemon --relay", "_daemon"} {
		if !strings.Contains(log, want) {
			t.Errorf("refresh log missing %q:\n%s", want, log)
		}
	}
}

// (b2) + (f) A launchd plist naming the old token is rewritten and
// re-registered via a detached child (bootout + bootstrap + kickstart -k) with
// no synchronous launchctl verbs.
func TestSelfUpgradeRefreshStaleLaunchd(t *testing.T) {
	h := newDaemonHarness(t, "darwin")
	var execCalled bool
	cfg := upgradeRefreshConfig(h, &execCalled)
	bin := filepath.Join(h.cache, "tunn")
	spec := daemonSpec(cfg, bin)
	staleSpec := spec
	staleSpec.Argv = []string{bin, "daemon", "--relay", "tunn.sh"}
	if err := os.MkdirAll(filepath.Dir(h.launchdPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.launchdPath(), []byte(usersvc.RenderLaunchd(staleSpec)), 0o644); err != nil {
		t.Fatal(err)
	}
	prevArgs := os.Args
	os.Args = staleSpec.Argv
	t.Cleanup(func() { os.Args = prevArgs })

	if err := upgrade(context.Background(), cfg, "bbbb", nil); err != nil {
		t.Fatalf("upgrade: %v", err)
	}
	if !execCalled {
		t.Fatal("execSelf was not called")
	}
	got, err := os.ReadFile(h.launchdPath())
	if err != nil {
		t.Fatalf("read plist: %v", err)
	}
	if want := usersvc.RenderLaunchd(spec); string(got) != want {
		t.Errorf("plist not rewritten to current spec:\ngot:\n%s\nwant:\n%s", got, want)
	}
	if len(h.calls) != 0 {
		t.Errorf("launchd refresh must run no synchronous launchctl verbs, got %v", h.calls)
	}
	if len(h.detached) != 1 {
		t.Fatalf("want 1 detached script, got %v", h.detached)
	}
	for _, want := range []string{"launchctl bootstrap", "kickstart -k"} {
		if !strings.Contains(h.detached[0], want) {
			t.Errorf("detached script missing %q:\n%s", want, h.detached[0])
		}
	}
	log := h.logString()
	for _, want := range []string{"refreshed", "daemon --relay", "_daemon"} {
		if !strings.Contains(log, want) {
			t.Errorf("refresh log missing %q:\n%s", want, log)
		}
	}
}

// (d) With no unit on disk (detached fallback), upgrade creates no unit
// and runs no service-manager verbs or detached scripts.
func TestSelfUpgradeRefreshNoUnit(t *testing.T) {
	for _, tc := range shellUnitCases {
		t.Run(tc.goos, func(t *testing.T) {
			h := newDaemonHarness(t, tc.goos)
			var execCalled bool
			if err := upgrade(context.Background(), upgradeRefreshConfig(h, &execCalled), "bbbb", nil); err != nil {
				t.Fatalf("upgrade: %v", err)
			}
			if !execCalled {
				t.Fatal("execSelf was not called")
			}
			if _, err := os.Stat(tc.path(h)); !os.IsNotExist(err) {
				t.Errorf("unit must not be created when absent (stat err = %v)", err)
			}
			if len(h.calls) != 0 || len(h.detached) != 0 {
				t.Errorf("unexpected service/detached calls: verbs=%v detached=%v", h.calls, h.detached)
			}
		})
	}
}

// (e) A failed unit refresh (e.g. daemon-reload fails) must not abort the
// upgrade: the unit is still rewritten, the failure is logged, and execSelf
// still runs.
func TestSelfUpgradeRefreshFailureDoesNotAbort(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	var execCalled bool
	cfg := upgradeRefreshConfig(h, &execCalled)
	bin := filepath.Join(h.cache, "tunn")
	spec := daemonSpec(cfg, bin)
	staleSpec := spec
	staleSpec.Argv = []string{bin, "daemon", "--relay", "tunn.sh"}
	if err := os.MkdirAll(filepath.Dir(h.systemdPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.systemdPath(), []byte(usersvc.RenderSystemd(staleSpec)), 0o644); err != nil {
		t.Fatal(err)
	}
	origRun := runService
	runService = func(name string, args ...string) ([]byte, error) {
		_, _ = origRun(name, args...)
		return []byte("Failed to connect to bus"), errors.New("exit status 1")
	}

	if err := upgrade(context.Background(), cfg, "bbbb", nil); err != nil {
		t.Fatalf("upgrade must not fail on refresh error, got: %v", err)
	}
	if !execCalled {
		t.Fatal("execSelf was not called after refresh failure")
	}
	got, err := os.ReadFile(h.systemdPath())
	if err != nil {
		t.Fatalf("read unit: %v", err)
	}
	if want := usersvc.RenderSystemd(spec); string(got) != want {
		t.Errorf("unit was not rewritten before daemon-reload failed:\ngot:\n%s\nwant:\n%s", got, want)
	}
	if !strings.Contains(h.logString(), "refreshing the systemd unit") {
		t.Errorf("expected refresh error to be logged, got %q", h.logString())
	}
}

// Active inbound Exit QUIC sessions must block self-upgrade while live and
// trigger the deferred upgrade as soon as the session ends.
func TestUpgradeDeferredWhileExitInboundActive(t *testing.T) {
	t.Parallel()
	p := newUpgradeProbe(t)
	var log lockedBuf
	srv := p.server(t, &log)
	srv.quietWindow = 5 * time.Second
	srv.quietCheck = 0 // rely on untrackExitConn triggering upgradeIfIdle

	_, devSigner, devKey, devFP := genTestKey(t)
	devSSHPub := devSigner.PublicKey()
	srv.setKeys([]string{devKey})

	q := new(quic.Conn)
	if !srv.authExitConnWithRoute(devSSHPub.Marshal(), devFP, q, "direct-lan", func() {}) {
		t.Fatal("authExitConnWithRoute returned false")
	}

	if n, _ := srv.busySessions(); n != 1 {
		t.Fatalf("busySessions() = %d, want 1 while inbound exit session active", n)
	}

	srv.upgradeOnWelcome(p.config(t), "bbbb")
	if p.execCount() != 0 {
		t.Fatalf("execCount = %d while inbound exit active, want 0", p.execCount())
	}
	if got := pending(srv); got != "bbbb" {
		t.Fatalf("pendingBuild = %q, want bbbb", got)
	}

	// Ending the inbound exit session must immediately fire the deferred upgrade.
	srv.untrackExitConn(devFP, q)
	eventually(t, 3*time.Second, "deferred upgrade did not fire after untrackExitConn", func() bool {
		return p.execCount() == 1
	})
}

// Config.BusyCheck (used by the unified daemon supervisor for active Device
// exit/proxy sessions) must defer self-upgrade while true and allow it once false.
func TestUpgradeDeferredWhileBusyCheckActive(t *testing.T) {
	t.Parallel()
	p := newUpgradeProbe(t)
	var log lockedBuf
	srv := p.server(t, &log)
	srv.quietWindow = 50 * time.Millisecond
	srv.quietCheck = 15 * time.Millisecond

	var busy atomic.Bool
	busy.Store(true)
	srv.busyCheck = busy.Load

	if n, _ := srv.busySessions(); n != 1 {
		t.Fatalf("busySessions() = %d, want 1 when BusyCheck() is true", n)
	}

	srv.upgradeOnWelcome(p.config(t), "bbbb")
	if p.execCount() != 0 {
		t.Fatalf("execCount = %d while BusyCheck() is true, want 0", p.execCount())
	}

	busy.Store(false)
	eventually(t, 3*time.Second, "deferred upgrade did not fire after BusyCheck cleared", func() bool {
		return p.execCount() == 1
	})
}

// TestUpgradeDelegatesToOnUpgradeReady verifies that when Config.OnUpgradeReady
// is set, internal/node downloads, checks abort/ctx, records upgrade.left, and
// delegates handoff to OnUpgradeReady(bin) without invoking reapChildren,
// refreshInstall, or execSelf directly.
func TestUpgradeDelegatesToOnUpgradeReady(t *testing.T) {
	t.Run("delegates after download and upgrade.left without direct reap/refresh/exec", func(t *testing.T) {
		h := newDaemonHarness(t, "linux")
		bin := filepath.Join(h.cache, "tunn")
		// Seed a stale systemd unit to verify refreshInstall is NOT run by internal/node.
		staleSpec := daemonSpec(Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state}, bin)
		staleSpec.Argv = []string{bin, "daemon", "--relay", "tunn.sh"}
		staleUnit := usersvc.RenderSystemd(staleSpec)
		if err := os.MkdirAll(h.state, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(h.systemdPath()), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(h.systemdPath(), []byte(staleUnit), 0o644); err != nil {
			t.Fatal(err)
		}

		var gotBin, leftAtCallback string
		var reapCalled, execCalled bool
		cfg := Config{
			CacheDir: h.cache,
			StateDir: h.state,
			Server:   "tunn.sh",
			Log:      &h.log,
			OnUpgradeReady: func(b string) error {
				gotBin = b
				leftAtCallback = upgradeLeft(h.state)
				return nil
			},
			hooks: &nodeHooks{
				selfBuild:      func() string { return "aaaa" },
				downloadClient: func(context.Context, Config, string) error { return nil },
				reapChildren:   func(time.Duration) { reapCalled = true },
				execSelf: func(string, []string, []string) error {
					execCalled = true
					return nil
				},
			},
		}

		if err := upgrade(context.Background(), cfg, "bbbb", func() bool { return false }); err != nil {
			t.Fatalf("upgrade: %v", err)
		}
		if gotBin != bin {
			t.Fatalf("OnUpgradeReady bin = %q, want %q", gotBin, bin)
		}
		if leftAtCallback != "aaaa" {
			t.Fatalf("upgrade.left at OnUpgradeReady = %q, want %q", leftAtCallback, "aaaa")
		}
		if reapCalled {
			t.Error("reapChildren must not be called by internal/node when OnUpgradeReady is set")
		}
		if execCalled {
			t.Error("execSelf must not be called by internal/node when OnUpgradeReady is set")
		}
		if len(h.calls) != 0 {
			t.Errorf("refreshInstall must not run when OnUpgradeReady is set; service calls = %v", h.calls)
		}
		gotUnit, err := os.ReadFile(h.systemdPath())
		if err != nil {
			t.Fatal(err)
		}
		if string(gotUnit) != staleUnit {
			t.Error("systemd unit was rewritten by internal/node despite OnUpgradeReady being set")
		}
	})

	t.Run("abort when busy skips OnUpgradeReady and upgrade.left", func(t *testing.T) {
		state := t.TempDir()
		called := false
		cfg := Config{
			CacheDir: t.TempDir(),
			StateDir: state,
			Server:   "tunn.sh",
			OnUpgradeReady: func(string) error {
				called = true
				return nil
			},
			hooks: &nodeHooks{
				selfBuild:      func() string { return "aaaa" },
				downloadClient: func(context.Context, Config, string) error { return nil },
			},
		}
		err := upgrade(context.Background(), cfg, "bbbb", func() bool { return true })
		if !errors.Is(err, errUpgradeAborted) {
			t.Fatalf("err = %v, want errUpgradeAborted", err)
		}
		if called {
			t.Error("OnUpgradeReady called despite abort=true")
		}
		if got := upgradeLeft(state); got != "" {
			t.Errorf("upgrade.left = %q, want empty after abort", got)
		}
	})

	t.Run("cancelled ctx skips OnUpgradeReady and upgrade.left", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		state := t.TempDir()
		called := false
		cfg := Config{
			CacheDir: t.TempDir(),
			StateDir: state,
			Server:   "tunn.sh",
			OnUpgradeReady: func(string) error {
				called = true
				return nil
			},
			hooks: &nodeHooks{
				selfBuild: func() string { return "aaaa" },
				downloadClient: func(context.Context, Config, string) error {
					cancel()
					return nil
				},
			},
		}
		err := upgrade(ctx, cfg, "bbbb", func() bool { return false })
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if called {
			t.Error("OnUpgradeReady called despite cancelled ctx")
		}
		if got := upgradeLeft(state); got != "" {
			t.Errorf("upgrade.left = %q, want empty after ctx cancel", got)
		}
	})
}

// windowsDaemonSpec must not duplicate --log when the supervisor has already
// appended --log to spec.Argv.
func TestWindowsDaemonSpecDoesNotDuplicateLogFlag(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := Config{
		CacheDir: dir,
		StateDir: dir,
		Server:   "tunn.sh",
	}
	spec := DaemonSpec(cfg, filepath.Join(dir, "tunn.exe"))
	spec.Argv = append(spec.Argv, "--port", "23456", "--no-panel", "--log", "/var/log/tunn-custom.log")

	winSpec := windowsDaemonSpec(spec, false)
	logFlags := 0
	for _, a := range winSpec.Argv {
		if a == "--log" || strings.HasPrefix(a, "--log=") {
			logFlags++
		}
	}
	if logFlags != 1 {
		t.Fatalf("windowsDaemonSpec duplicated --log (%d times): %v", logFlags, winSpec.Argv)
	}
}

// Failed immediate welcome upgrades must not block upgradeOnWelcome and must
// retry asynchronously using the default 30s -> 2m -> 5m bounded backoff until
// a subsequent attempt succeeds.
func TestUpgradeRetryImmediatePathBackoffAndSucceed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := newUpgradeProbe(t)
		var log lockedBuf
		srv := p.server(t, &log)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv.ctx = ctx

		var calls atomic.Int32
		p.download = func(string) error {
			if calls.Add(1) <= 2 {
				return errors.New("checksum mismatch for tunn client (got 111111111111…, want 222222222222…)")
			}
			return nil
		}

		start := time.Now()
		srv.upgradeOnWelcome(p.config(t), "bbbb")
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("upgradeOnWelcome blocked for %v; must return immediately on failure", elapsed)
		}
		synctest.Wait()
		if got := len(p.downloaded()); got != 1 {
			t.Fatalf("downloads after welcome = %d, want 1", got)
		}
		if got := pending(srv); got != "bbbb" {
			t.Fatalf("pendingBuild = %q after first failure, want bbbb still armed", got)
		}

		// First backoff is 30s: must not fire early at 29s.
		time.Sleep(29 * time.Second)
		synctest.Wait()
		if got := len(p.downloaded()); got != 1 {
			t.Fatalf("downloads at 29s = %d, want 1", got)
		}

		// At 30s, retry #1 runs and fails; schedules retry #2 in 2m.
		time.Sleep(1 * time.Second)
		synctest.Wait()
		if got := len(p.downloaded()); got != 2 {
			t.Fatalf("downloads at 30s = %d, want 2", got)
		}
		if n := p.execCount(); n != 0 {
			t.Fatalf("execCount at 30s = %d, want 0", n)
		}

		// Second backoff is 2m: must not fire early at +1m59s.
		time.Sleep(1*time.Minute + 59*time.Second)
		synctest.Wait()
		if got := len(p.downloaded()); got != 2 {
			t.Fatalf("downloads at 2m29s = %d, want 2", got)
		}

		// At +2m, retry #2 runs and succeeds.
		time.Sleep(1 * time.Second)
		synctest.Wait()
		if got := len(p.downloaded()); got != 3 {
			t.Fatalf("downloads at 2m30s = %d, want 3", got)
		}
		if n := p.execCount(); n != 1 {
			t.Fatalf("execCount = %d, want 1", n)
		}
		if got := pending(srv); got != "" {
			t.Fatalf("pendingBuild = %q after retry succeeded, want cleared", got)
		}
		if s := log.String(); !strings.Contains(s, "retrying in 30s (attempt 1/3)") || !strings.Contains(s, "retrying in 2m0s (attempt 2/3)") {
			t.Errorf("log missing expected retry schedule: %q", s)
		}
	})
}

// Deferred upgrades (busy at welcome, triggered on teardown) must use the same
// bounded backoff retry scheduler without quietWatch bypassing the backoff.
func TestUpgradeRetryDeferredPathBackoffAndSucceed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := newUpgradeProbe(t)
		var log lockedBuf
		srv := p.server(t, &log)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv.ctx = ctx
		srv.quietCheck = 1 * time.Second
		srv.upgradeRetryBackoffs = []time.Duration{5 * time.Second, 15 * time.Second}

		var calls atomic.Int32
		p.download = func(string) error {
			if calls.Add(1) == 1 {
				return errors.New("checksum mismatch for tunn client (got aaaaaaaaaaaa…, want bbbbbbbbbbbb…)")
			}
			return nil
		}

		sc := trackBusy(srv)
		srv.upgradeOnWelcome(p.config(t), "bbbb")
		synctest.Wait()
		if got := len(p.downloaded()); got != 0 {
			t.Fatalf("downloads while busy = %d, want 0", got)
		}

		// Session ends -> deferred upgrade runs and fails on first attempt.
		srv.untrackConn(sc)
		synctest.Wait()
		if got := len(p.downloaded()); got != 1 {
			t.Fatalf("downloads after teardown = %d, want 1", got)
		}
		if got := pending(srv); got != "bbbb" {
			t.Fatalf("pendingBuild = %q after deferred failure, want bbbb", got)
		}

		// quietCheck ticks every 1s, but must not bypass the 5s retry backoff.
		time.Sleep(4 * time.Second)
		synctest.Wait()
		if got := len(p.downloaded()); got != 1 {
			t.Fatalf("downloads during backoff (4s) = %d, want 1", got)
		}

		// At 5s, retry #1 fires and succeeds.
		time.Sleep(1 * time.Second)
		synctest.Wait()
		if got := len(p.downloaded()); got != 2 {
			t.Fatalf("downloads at 5s = %d, want 2", got)
		}
		if n := p.execCount(); n != 1 {
			t.Fatalf("execCount = %d, want 1", n)
		}
		if got := pending(srv); got != "" {
			t.Fatalf("pendingBuild = %q after retry succeeded, want cleared", got)
		}
	})
}

// Once all bounded retry attempts fail, pendingBuild must be cleared and no
// further retries may be scheduled until the next connect.
func TestUpgradeRetryExhaustedClearsPendingBuild(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := newUpgradeProbe(t)
		var log lockedBuf
		srv := p.server(t, &log)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv.ctx = ctx

		p.download = func(string) error {
			return errors.New("checksum mismatch for tunn client (got 111111111111…, want 222222222222…)")
		}

		srv.upgradeOnWelcome(p.config(t), "bbbb")
		synctest.Wait()
		if got := len(p.downloaded()); got != 1 {
			t.Fatalf("initial downloads = %d, want 1", got)
		}

		// Walk through all 3 default retries: 30s, 2m, 5m.
		for i, step := range []time.Duration{30 * time.Second, 2 * time.Minute, 5 * time.Minute} {
			time.Sleep(step)
			synctest.Wait()
			want := i + 2
			if got := len(p.downloaded()); got != want {
				t.Fatalf("after retry #%d (%v): downloads = %d, want %d", i+1, step, got, want)
			}
		}

		if got := pending(srv); got != "" {
			t.Fatalf("pendingBuild = %q after retries exhausted, want cleared", got)
		}
		if n := p.execCount(); n != 0 {
			t.Fatalf("execCount = %d, want 0", n)
		}
		if s := log.String(); !strings.Contains(s, "retries exhausted, will retry on the next connect") {
			t.Errorf("log missing exhaustion message: %q", s)
		}

		// No further downloads after exhaustion.
		time.Sleep(15 * time.Minute)
		synctest.Wait()
		if got := len(p.downloaded()); got != 4 {
			t.Fatalf("downloads after exhaustion = %d, want 4", got)
		}
	})
}

// A newer welcome must cancel any in-flight retry timer for the older build
// and reset the retry attempt counter for the newly advertised build.
func TestUpgradeRetryCancelledByNewerWelcome(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := newUpgradeProbe(t)
		var log lockedBuf
		srv := p.server(t, &log)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv.ctx = ctx
		srv.upgradeRetryBackoffs = []time.Duration{10 * time.Second, 30 * time.Second}

		var ccccCalls atomic.Int32
		p.download = func(want string) error {
			if want == "bbbb" {
				return errors.New("stale bbbb")
			}
			if ccccCalls.Add(1) <= 2 {
				return errors.New("transient cccc")
			}
			return nil
		}

		// bbbb fails initially and on retry #1 (10s), scheduling retry #2 in 30s.
		srv.upgradeOnWelcome(p.config(t), "bbbb")
		synctest.Wait()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if got := p.downloaded(); !slices.Equal(got, []string{"bbbb", "bbbb"}) {
			t.Fatalf("downloaded = %v, want [bbbb bbbb]", got)
		}

		// 5s later (while bbbb retry #2 is still waiting), a newer welcome for cccc arrives.
		time.Sleep(5 * time.Second)
		srv.upgradeOnWelcome(p.config(t), "cccc")
		synctest.Wait()

		// cccc gets a fresh retry budget starting at 10s (not 30s), and bbbb must never fire again.
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if got := p.downloaded(); !slices.Equal(got, []string{"bbbb", "bbbb", "cccc", "cccc"}) {
			t.Fatalf("downloaded after cccc retry #1 = %v, want [bbbb bbbb cccc cccc]", got)
		}

		// Advance past when bbbb's cancelled 30s timer would have fired (15s remaining) and up to cccc retry #2 (30s).
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if got := p.downloaded(); !slices.Equal(got, []string{"bbbb", "bbbb", "cccc", "cccc", "cccc"}) {
			t.Fatalf("downloaded after cccc retry #2 = %v, want [bbbb bbbb cccc cccc cccc]", got)
		}
		if n := p.execCount(); n != 1 {
			t.Fatalf("execCount = %d, want 1", n)
		}
		if got := pending(srv); got != "" {
			t.Fatalf("pendingBuild = %q, want cleared", got)
		}
	})
}

// Cancelling the daemon context while a retry timer is armed must stop the
// timer goroutine cleanly without firing any retry or leaking goroutines.
func TestUpgradeRetryCancelledByContext(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := newUpgradeProbe(t)
		var log lockedBuf
		srv := p.server(t, &log)
		ctx, cancel := context.WithCancel(context.Background())
		srv.ctx = ctx

		p.download = func(string) error {
			return errors.New("checksum mismatch for tunn client (got 111111111111…, want 222222222222…)")
		}

		srv.upgradeOnWelcome(p.config(t), "bbbb")
		synctest.Wait()
		srv.mu.RLock()
		retryArmed := srv.upgradeRetryPending
		srv.mu.RUnlock()
		if !retryArmed {
			t.Fatal("upgradeRetryPending = false after failure, want true")
		}

		time.Sleep(5 * time.Second)
		cancel()
		synctest.Wait()

		srv.mu.RLock()
		retryStillArmed := srv.upgradeRetryPending
		srv.mu.RUnlock()
		if retryStillArmed {
			t.Fatal("upgradeRetryPending = true after ctx cancel, want false")
		}

		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if got := len(p.downloaded()); got != 1 {
			t.Fatalf("downloads after ctx cancel = %d, want 1", got)
		}
	})
}

// If a session opens before a scheduled retry timer fires, firing the timer
// must defer to startQuietWatch without interrupting the live session or
// burning a retry attempt, and complete once the session falls quiet.
func TestUpgradeRetryDefersToQuietWatchWhenBusy(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		p := newUpgradeProbe(t)
		var log lockedBuf
		srv := p.server(t, &log)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		srv.ctx = ctx
		srv.quietWindow = 2 * time.Minute
		srv.quietCheck = 10 * time.Second
		srv.upgradeRetryBackoffs = []time.Duration{30 * time.Second}

		var calls atomic.Int32
		var midDownloadSession *ssh.ServerConn
		p.download = func(string) error {
			switch calls.Add(1) {
			case 1:
				return errors.New("checksum mismatch for tunn client (got 111111111111…, want 222222222222…)")
			case 2:
				// Simulate a session opening mid-download on the first retry -> errUpgradeAborted.
				// This must NOT consume the remaining retry budget.
				midDownloadSession = trackBusy(srv)
				return nil
			default:
				return nil
			}
		}

		srv.upgradeOnWelcome(p.config(t), "bbbb")
		synctest.Wait()
		if got := len(p.downloaded()); got != 1 {
			t.Fatalf("initial downloads = %d, want 1", got)
		}

		// A session opens at t=10s before the 30s retry fires.
		time.Sleep(10 * time.Second)
		sc := trackBusy(srv)

		// Retry timer fires at t=30s while sc is active: must defer to quietWatch without downloading.
		time.Sleep(20 * time.Second)
		synctest.Wait()
		if got := len(p.downloaded()); got != 1 {
			t.Fatalf("downloads while busy at retry firing = %d, want 1", got)
		}
		if n := p.execCount(); n != 0 {
			t.Fatalf("execCount while busy = %d, want 0", n)
		}
		srv.mu.RLock()
		watching := srv.quietWatch
		srv.mu.RUnlock()
		if !watching {
			t.Fatal("quietWatch = false after busy retry wakeup, want true")
		}

		// Once sc has been silent past quietWindow (2m from t=10s -> t=2m10s), quietWatch fires download #2,
		// which aborts mid-download because midDownloadSession opens.
		time.Sleep(1*time.Minute + 50*time.Second)
		synctest.Wait()
		if got := len(p.downloaded()); got != 2 {
			t.Fatalf("downloads after first session fell quiet = %d, want 2", got)
		}
		if n := p.execCount(); n != 0 {
			t.Fatalf("execCount after errUpgradeAborted = %d, want 0", n)
		}
		if got := pending(srv); got != "bbbb" {
			t.Fatalf("pendingBuild = %q after errUpgradeAborted, want bbbb still armed", got)
		}

		// End both sessions -> upgrade runs download #3 and succeeds even though max retries was 1.
		srv.untrackConn(sc)
		srv.untrackConn(midDownloadSession)
		synctest.Wait()
		if got := len(p.downloaded()); got != 3 {
			t.Fatalf("downloads after teardown = %d, want 3", got)
		}
		if n := p.execCount(); n != 1 {
			t.Fatalf("execCount = %d, want 1", n)
		}
		if got := pending(srv); got != "" {
			t.Fatalf("pendingBuild = %q after completion, want cleared", got)
		}
		// Let quietWatch observe cleared pendingBuild and exit cleanly before synctest returns.
		time.Sleep(srv.quietCheck)
		synctest.Wait()
	})
}

// TestHandshakeWelcomeUpgradeDoesNotBlockAcceptOrRevocation proves that a
// stalled welcome-triggered self-upgrade download runs asynchronously on
// runUpgrade and does not block handshake() from running ctrl.Recv() or
// sess.AcceptStream():
//  1. While downloadClient is blocked, handshake() immediately accepts
//     incoming relayed SSH streams and enforces proto.TypeKeys revocations.
//  2. An active relayed session opened during the stalled download triggers
//     abort (!s.idle()) when the download finishes, keeping the build armed
//     without re-execing or recording upgrade.left until the session ends.
//  3. Cancelling daemon context (s.upgradeCtx()) cleanly aborts an in-flight
//     stalled download with zero leaked goroutines.
func TestHandshakeWelcomeUpgradeDoesNotBlockAcceptOrRevocation(t *testing.T) {
	t.Run("stalled download allows AcceptStream, TypeKeys revocation, and aborts when busy", func(t *testing.T) {
		t.Setenv("TUNN_SYNC", "")

		cacheDir, bin := eligibleCache(t)
		dataDir := t.TempDir()
		stateDir := t.TempDir()
		if err := prefs.Save(dataDir, prefs.Prefs{SSHConfig: false, Skill: false, AutoUpdate: true}); err != nil {
			t.Fatal(err)
		}

		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		clientSess, err := yamux.Client(c1, yamuxcfg.Config())
		if err != nil {
			t.Fatal(err)
		}
		defer clientSess.Close()
		serverSess, err := yamux.Server(c2, yamuxcfg.Config())
		if err != nil {
			t.Fatal(err)
		}
		defer serverSess.Close()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		srv := newInnerServer(hostKey(t), "")
		srv.ctx = ctx
		srv.log = &lockedBuf{}
		srv.quietCheck = 10 * time.Millisecond

		key1, key2 := signer(t), signer(t)
		authKey1 := string(ssh.MarshalAuthorizedKey(key1.PublicKey()))
		authKey2 := string(ssh.MarshalAuthorizedKey(key2.PublicKey()))

		dlStarted := make(chan struct{})
		dlRelease := make(chan struct{})
		var dlCalls, execCalls atomic.Int32

		cfg := Config{
			Server:   "tunn.sh",
			SSH:      []string{"ssh"},
			CacheDir: cacheDir,
			StateDir: stateDir,
			DataDir:  dataDir,
			Log:      &lockedBuf{},
			hooks: &nodeHooks{
				selfBuild: func() string { return "aaaa" },
				execPath:  func() (string, error) { return bin, nil },
				downloadClient: func(dctx context.Context, _ Config, _ string) error {
					if dlCalls.Add(1) == 1 {
						close(dlStarted)
						select {
						case <-dlRelease:
							return nil
						case <-dctx.Done():
							return dctx.Err()
						}
					}
					return nil
				},
				execSelf: func(string, []string, []string) error {
					execCalls.Add(1)
					return nil
				},
				reapChildren: func(time.Duration) {},
			},
		}

		var connected bool
		hsDone := make(chan error, 1)
		go func() {
			hsDone <- handshake(clientSess, cfg, srv, nil, &connected, false)
		}()

		ctrlSt, err := serverSess.AcceptStream()
		if err != nil {
			t.Fatalf("relay AcceptStream (ctrl): %v", err)
		}
		ctrl := proto.NewConn(ctrlSt)
		if _, err := ctrl.Recv(); err != nil {
			t.Fatalf("relay Recv(hello): %v", err)
		}
		if err := ctrl.Send(proto.Msg{
			Type:           proto.TypeWelcome,
			Room:           "r1",
			Name:           "node1",
			Build:          "bbbb",
			AuthorizedKeys: []string{authKey1, authKey2},
		}); err != nil {
			t.Fatalf("relay Send(welcome): %v", err)
		}

		select {
		case <-dlStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("welcome upgrade never started its download")
		}

		dialRelayedSSH := func(k ssh.Signer) *ssh.Client {
			t.Helper()
			st, err := serverSess.OpenStream()
			if err != nil {
				t.Fatalf("relay OpenStream: %v", err)
			}
			if err := proto.WriteStreamHeader(st, proto.StreamSSH); err != nil {
				_ = st.Close()
				t.Fatalf("WriteStreamHeader: %v", err)
			}
			cc, chans, reqs, err := ssh.NewClientConn(st, "tunn.sh", &ssh.ClientConfig{
				User:            "dev",
				Auth:            []ssh.AuthMethod{ssh.PublicKeys(k)},
				HostKeyCallback: ssh.FixedHostKey(srv.hostKey.PublicKey()),
				Timeout:         5 * time.Second,
			})
			if err != nil {
				_ = st.Close()
				t.Fatalf("relayed SSH handshake while download stalled: %v", err)
			}
			return ssh.NewClient(cc, chans, reqs)
		}

		// While the welcome download is still stalled, handshake() must already
		// accept incoming relayed streams.
		cl1 := dialRelayedSSH(key1)
		defer cl1.Close()
		cl2 := dialRelayedSSH(key2)
		defer cl2.Close()

		eventually(t, 5*time.Second, "both relayed SSH sessions to be tracked busy", func() bool {
			n, _ := srv.busySessions()
			return n == 2
		})

		// While the download is still stalled, ctrl.Recv() must process
		// TypeKeys revocations immediately: revoke key2 while keeping key1.
		cl2Done := make(chan error, 1)
		go func() { cl2Done <- cl2.Wait() }()
		if err := ctrl.Send(proto.Msg{
			Type:           proto.TypeKeys,
			AuthorizedKeys: []string{authKey1},
		}); err != nil {
			t.Fatalf("relay Send(TypeKeys): %v", err)
		}
		select {
		case <-cl2Done:
		case <-time.After(5 * time.Second):
			t.Fatal("revoked relayed SSH session stayed open while welcome download was stalled")
		}

		// cl1 is still open and busy; unblocking the stalled download must
		// observe abort (!s.idle()) and defer the upgrade rather than re-execing.
		close(dlRelease)
		eventually(t, 5*time.Second, "aborted welcome upgrade did not settle", func() bool {
			srv.mu.RLock()
			defer srv.mu.RUnlock()
			return !srv.upgrading && srv.quietWatch
		})
		if n := execCalls.Load(); n != 0 {
			t.Fatalf("execSelf ran %d times while relayed session was active; want 0", n)
		}
		if got := pending(srv); got != "bbbb" {
			t.Fatalf("pendingBuild = %q after abort, want %q", got, "bbbb")
		}
		if got := upgradeLeft(stateDir); got != "" {
			t.Fatalf("upgrade.left = %q after abort, want empty", got)
		}

		// Closing the last active session lets the deferred upgrade complete.
		_ = cl1.Close()
		eventually(t, 5*time.Second, "deferred upgrade did not complete after session closed", func() bool {
			srv.mu.RLock()
			upgrading := srv.upgrading
			srv.mu.RUnlock()
			return execCalls.Load() == 1 && !upgrading
		})
		if got := pending(srv); got != "" {
			t.Errorf("pendingBuild = %q after upgrade completed, want cleared", got)
		}
		if got := dlCalls.Load(); got != 2 {
			t.Errorf("download calls = %d, want 2 (1 aborted + 1 after idle)", got)
		}
		if got := upgradeLeft(stateDir); got != "aaaa" {
			t.Errorf("upgrade.left = %q after upgrade completed, want %q", got, "aaaa")
		}

		cancel()
		_ = serverSess.Close()
		_ = clientSess.Close()
		select {
		case <-hsDone:
		case <-time.After(5 * time.Second):
			t.Fatal("handshake did not exit after closing yamux session")
		}
		disarm(t, srv)
	})

	t.Run("cancelling daemon ctx aborts stalled download cleanly with zero leaked goroutines", func(t *testing.T) {
		t.Setenv("TUNN_SYNC", "")

		// Part 1: synctest bubble enforces zero leaked goroutines on return.
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			srv := newInnerServer(hostKey(t), "")
			srv.ctx = ctx
			srv.log = &lockedBuf{}

			dlStarted := make(chan struct{})
			dlErrCh := make(chan error, 1)
			var execCalls atomic.Int32

			cfg := Config{
				CacheDir: t.TempDir(),
				Server:   "tunn.sh",
				hooks: &nodeHooks{
					downloadClient: func(dctx context.Context, _ Config, _ string) error {
						close(dlStarted)
						<-dctx.Done()
						dlErrCh <- dctx.Err()
						return dctx.Err()
					},
					execSelf: func(string, []string, []string) error {
						execCalls.Add(1)
						return nil
					},
					reapChildren: func(time.Duration) {},
				},
			}

			start := time.Now()
			srv.upgradeOnWelcome(cfg, "bbbb")
			if elapsed := time.Since(start); elapsed != 0 {
				t.Fatalf("upgradeOnWelcome blocked for %v; want immediate return", elapsed)
			}

			<-dlStarted
			cancel()
			if err := <-dlErrCh; !errors.Is(err, context.Canceled) {
				t.Fatalf("download ctx err = %v, want context.Canceled", err)
			}
			synctest.Wait()

			srv.mu.RLock()
			upgrading := srv.upgrading
			retryPending := srv.upgradeRetryPending
			quietWatch := srv.quietWatch
			srv.mu.RUnlock()
			if upgrading || retryPending || quietWatch {
				t.Fatalf("state after ctx cancel: upgrading=%v retryPending=%v quietWatch=%v, want all false",
					upgrading, retryPending, quietWatch)
			}
			if n := execCalls.Load(); n != 0 {
				t.Fatalf("execSelf ran %d times after ctx cancel, want 0", n)
			}
		})

		// Part 2: end-to-end handshake() with an unsynchronized bytes.Buffer as
		// cfg.Log verifies syncLogWriter thread safety and ctx cancellation.
		cacheDir, bin := eligibleCache(t)
		dataDir := t.TempDir()
		if err := prefs.Save(dataDir, prefs.Prefs{SSHConfig: false, Skill: false, AutoUpdate: true}); err != nil {
			t.Fatal(err)
		}

		c1, c2 := net.Pipe()
		defer c1.Close()
		defer c2.Close()

		clientSess, err := yamux.Client(c1, yamuxcfg.Config())
		if err != nil {
			t.Fatal(err)
		}
		defer clientSess.Close()
		serverSess, err := yamux.Server(c2, yamuxcfg.Config())
		if err != nil {
			t.Fatal(err)
		}
		defer serverSess.Close()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		srv := newInnerServer(hostKey(t), "")
		srv.ctx = ctx
		srv.log = &lockedBuf{}

		dlStarted := make(chan struct{})
		dlErrCh := make(chan error, 1)
		var execCalls atomic.Int32
		var rawLog bytes.Buffer

		cfg := Config{
			Server:   "tunn.sh",
			SSH:      []string{"ssh"},
			CacheDir: cacheDir,
			StateDir: t.TempDir(),
			DataDir:  dataDir,
			Log:      &rawLog,
			hooks: &nodeHooks{
				selfBuild: func() string { return "aaaa" },
				execPath:  func() (string, error) { return bin, nil },
				downloadClient: func(dctx context.Context, _ Config, _ string) error {
					close(dlStarted)
					<-dctx.Done()
					dlErrCh <- dctx.Err()
					return dctx.Err()
				},
				execSelf: func(string, []string, []string) error {
					execCalls.Add(1)
					return nil
				},
				reapChildren: func(time.Duration) {},
			},
		}

		var connected bool
		hsDone := make(chan error, 1)
		go func() {
			hsDone <- handshake(clientSess, cfg, srv, nil, &connected, false)
		}()

		ctrlSt, err := serverSess.AcceptStream()
		if err != nil {
			t.Fatalf("relay AcceptStream (ctrl): %v", err)
		}
		ctrl := proto.NewConn(ctrlSt)
		if _, err := ctrl.Recv(); err != nil {
			t.Fatalf("relay Recv(hello): %v", err)
		}
		if err := ctrl.Send(proto.Msg{
			Type:  proto.TypeWelcome,
			Room:  "r1",
			Name:  "node1",
			Build: "bbbb",
		}); err != nil {
			t.Fatalf("relay Send(welcome): %v", err)
		}

		select {
		case <-dlStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("welcome upgrade never started its download")
		}

		cancel()
		select {
		case err := <-dlErrCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("download ctx err = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("stalled welcome download did not observe ctx cancellation")
		}

		eventually(t, 5*time.Second, "upgrade state did not clear after ctx cancel", func() bool {
			srv.mu.RLock()
			defer srv.mu.RUnlock()
			return !srv.upgrading && !srv.upgradeRetryPending && !srv.quietWatch
		})

		_ = serverSess.Close()
		_ = clientSess.Close()
		select {
		case <-hsDone:
		case <-time.After(5 * time.Second):
			t.Fatal("handshake did not exit after closing yamux session")
		}
		if n := execCalls.Load(); n != 0 {
			t.Fatalf("execSelf ran %d times after ctx cancel, want 0", n)
		}
		if !strings.Contains(rawLog.String(), "connected to r1 as node1") {
			t.Errorf("handshake log missing welcome line: %q", rawLog.String())
		}
	})
}
