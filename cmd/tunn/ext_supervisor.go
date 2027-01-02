package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/pkg/ext"
)

const (
	defaultExtInitialBackoff = 1 * time.Second
	defaultExtMaxBackoff     = 30 * time.Second
	defaultExtHealthyWindow  = 30 * time.Second
	defaultExtStopGrace      = 3 * time.Second
)

// extProcess abstracts one running extension child process so extSupervisor
// can be tested deterministically without real OS process races or wall-clock
// sleeps.
type extProcess interface {
	Wait() error
	Stop(grace time.Duration) error
}

// extProcessStarter spawns one extension child process.
type extProcessStarter func(ctx context.Context, name, binPath string, envv []string, stdout, stderr io.Writer, grace time.Duration) (extProcess, error)

type extSupervisorConfig struct {
	CacheDir       func() string
	StateDir       func() string
	ConfigDir      func() string
	SockPath       string
	GOOS           string
	Ring           *logRing
	FileOut        io.Writer
	Start          extProcessStarter
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	HealthyWindow  time.Duration
	StopGrace      time.Duration
}

type extWorker struct {
	name   string
	cancel context.CancelFunc
	done   chan struct{}

	mu   sync.Mutex
	proc extProcess
}

// extSupervisor manages supervised extension child processes under
// daemonSupervisor. Each enabled extension runs `$TUNN_CACHE/tunn-<name>[.exe]`
// with TUNN_DAEMON_SOCK, TUNN_STATE, and TUNN_CONFIG explicitly injected,
// stdout/stderr piped into logRing tagged "ext:<name>", and bounded restart
// backoff.
type extSupervisor struct {
	parentCtx context.Context
	cfg       extSupervisorConfig

	mu      sync.Mutex
	closed  bool
	workers map[string]*extWorker
}

func newExtSupervisor(parentCtx context.Context, cfg extSupervisorConfig) *extSupervisor {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if cfg.CacheDir == nil {
		cfg.CacheDir = env.CacheDir
	}
	if cfg.StateDir == nil {
		cfg.StateDir = env.StateDir
	}
	if cfg.ConfigDir == nil {
		cfg.ConfigDir = env.ConfigDir
	}
	if cfg.GOOS == "" {
		cfg.GOOS = appDeps.effectiveGOOS()
	}
	if cfg.Start == nil {
		cfg.Start = func(ctx context.Context, _ string, binPath string, envv []string, stdout, stderr io.Writer, grace time.Duration) (extProcess, error) {
			return startExtProcessOS(ctx, binPath, envv, stdout, stderr, grace)
		}
	}
	if cfg.InitialBackoff <= 0 {
		cfg.InitialBackoff = defaultExtInitialBackoff
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = defaultExtMaxBackoff
	}
	if cfg.HealthyWindow <= 0 {
		cfg.HealthyWindow = defaultExtHealthyWindow
	}
	if cfg.StopGrace <= 0 {
		cfg.StopGrace = defaultExtStopGrace
	}
	return &extSupervisor{
		parentCtx: parentCtx,
		cfg:       cfg,
		workers:   make(map[string]*extWorker),
	}
}

func (s *extSupervisor) binaryPath(name string) string {
	return filepath.Join(s.cfg.CacheDir(), selfupdate.ExtBinaryNameFor(name, s.cfg.GOOS))
}

func (s *extSupervisor) buildChildEnv() []string {
	return extChildEnv(env.SubprocessEnv(), s.cfg.SockPath, s.cfg.StateDir(), s.cfg.ConfigDir())
}

// extChildEnv builds a child process environment with TUNN_DAEMON_SOCK,
// TUNN_STATE, and TUNN_CONFIG explicitly set (replacing any inherited values
// case-insensitively so Windows Task Scheduler processes always see the
// daemon's resolved directories).
func extChildEnv(base []string, sockPath, stateDir, configDir string) []string {
	out := make([]string, 0, len(base)+3)
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, "TUNN_DAEMON_SOCK") ||
			strings.EqualFold(k, "TUNN_STATE") ||
			strings.EqualFold(k, "TUNN_CONFIG") {
			continue
		}
		out = append(out, kv)
	}
	if sockPath != "" {
		out = append(out, "TUNN_DAEMON_SOCK="+sockPath)
	}
	if stateDir != "" {
		out = append(out, "TUNN_STATE="+stateDir)
	}
	if configDir != "" {
		out = append(out, "TUNN_CONFIG="+configDir)
	}
	return out
}

func (s *extSupervisor) logWriter(name string) io.Writer {
	source := logSourceExtPrefix + name
	if s.cfg.Ring != nil {
		return s.cfg.Ring.TaggedWriter(source, s.cfg.FileOut)
	}
	if s.cfg.FileOut != nil {
		return s.cfg.FileOut
	}
	return io.Discard
}

// Start begins supervising extension name if it is not already supervised.
func (s *extSupervisor) Start(name string) error {
	if !ext.ValidName(name) {
		return fmt.Errorf("invalid extension name %q", name)
	}
	s.mu.Lock()
	if s.closed || s.parentCtx.Err() != nil {
		s.mu.Unlock()
		return errDaemonShuttingDown
	}
	if _, exists := s.workers[name]; exists {
		s.mu.Unlock()
		return nil
	}
	wctx, cancel := context.WithCancel(s.parentCtx)
	w := &extWorker{
		name:   name,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	s.workers[name] = w
	s.mu.Unlock()

	go s.runWorker(wctx, w)
	return nil
}

// Stop stops extension name and blocks until its child process has exited and
// been reaped (no zombies, no Windows locked-binary ReplaceFile races).
func (s *extSupervisor) Stop(name string) {
	s.mu.Lock()
	w, ok := s.workers[name]
	if ok {
		delete(s.workers, name)
	}
	s.mu.Unlock()
	if !ok {
		return
	}
	s.stopWorker(w)
}

// Restart stops extension name (waiting for Wait() to complete) and starts a
// fresh instance.
func (s *extSupervisor) Restart(name string) error {
	if !ext.ValidName(name) {
		return fmt.Errorf("invalid extension name %q", name)
	}
	s.Stop(name)
	return s.Start(name)
}

// Sync reconciles running supervised extensions with desired prefs.Node.Ext.
func (s *extSupervisor) Sync(desired map[string]prefs.ExtPrefs) {
	want := make(map[string]bool)
	for name, ep := range desired {
		if ep.Enabled && ext.ValidName(name) {
			want[name] = true
		}
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	var toStop []*extWorker
	for name, w := range s.workers {
		if !want[name] {
			delete(s.workers, name)
			toStop = append(toStop, w)
		}
	}
	s.mu.Unlock()

	s.stopWorkersParallel(toStop)

	names := make([]string, 0, len(want))
	for name := range want {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		_ = s.Start(name)
	}
}

// StopAll stops all currently supervised extension children and waits for all
// of them to be reaped, while keeping the supervisor reusable (e.g. if Node
// stops and restarts later under a multi-subsystem daemon).
func (s *extSupervisor) StopAll() {
	s.mu.Lock()
	workers := make([]*extWorker, 0, len(s.workers))
	for name, w := range s.workers {
		delete(s.workers, name)
		workers = append(workers, w)
	}
	s.mu.Unlock()
	s.stopWorkersParallel(workers)
}

// Close permanently stops and reaps all supervised extension children and
// prevents any new ones from starting (called on daemon shutdown & ExecSelf).
func (s *extSupervisor) Close() {
	s.mu.Lock()
	s.closed = true
	workers := make([]*extWorker, 0, len(s.workers))
	for name, w := range s.workers {
		delete(s.workers, name)
		workers = append(workers, w)
	}
	s.mu.Unlock()
	s.stopWorkersParallel(workers)
}

// IsSupervised reports whether name is currently supervised.
func (s *extSupervisor) IsSupervised(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.workers[name]
	return ok
}

func (s *extSupervisor) stopWorkersParallel(workers []*extWorker) {
	if len(workers) == 0 {
		return
	}
	var wg sync.WaitGroup
	for _, w := range workers {
		wg.Add(1)
		go func(wk *extWorker) {
			defer wg.Done()
			s.stopWorker(wk)
		}(w)
	}
	wg.Wait()
}

func (s *extSupervisor) stopWorker(w *extWorker) {
	w.cancel()
	w.mu.Lock()
	proc := w.proc
	w.mu.Unlock()
	if proc != nil {
		_ = proc.Stop(s.cfg.StopGrace)
	}
	<-w.done
}

func (s *extSupervisor) runWorker(ctx context.Context, w *extWorker) {
	defer close(w.done)

	logw := s.logWriter(w.name)
	backoff := s.cfg.InitialBackoff
	missingLogged := false

	for {
		if ctx.Err() != nil {
			return
		}

		binPath := s.binaryPath(w.name)
		envv := s.buildChildEnv()
		startedAt := time.Now()

		proc, err := s.cfg.Start(ctx, w.name, binPath, envv, logw, logw, s.cfg.StopGrace)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, os.ErrNotExist) {
				if !missingLogged {
					fmt.Fprintf(logw, "extension %q binary not found at %s; waiting\n", w.name, binPath)
					missingLogged = true
				}
			} else {
				fmt.Fprintf(logw, "start %s failed: %v (retrying in %s)\n", binPath, err, backoff)
			}
			if !waitExtBackoff(ctx, backoff) {
				return
			}
			backoff = nextExtBackoff(backoff, s.cfg.MaxBackoff)
			continue
		}
		missingLogged = false

		w.mu.Lock()
		w.proc = proc
		w.mu.Unlock()

		// If ctx was cancelled concurrently between Start and storing w.proc,
		// ensure the process is stopped promptly.
		if ctx.Err() != nil {
			_ = proc.Stop(s.cfg.StopGrace)
		}

		waitErr := proc.Wait()

		w.mu.Lock()
		if w.proc == proc {
			w.proc = nil
		}
		w.mu.Unlock()

		if ctx.Err() != nil {
			return
		}

		if time.Since(startedAt) >= s.cfg.HealthyWindow {
			backoff = s.cfg.InitialBackoff
		}
		if waitErr != nil {
			fmt.Fprintf(logw, "extension %q exited (%v); restarting in %s\n", w.name, waitErr, backoff)
		} else {
			fmt.Fprintf(logw, "extension %q exited cleanly; restarting in %s\n", w.name, backoff)
		}
		if !waitExtBackoff(ctx, backoff) {
			return
		}
		backoff = nextExtBackoff(backoff, s.cfg.MaxBackoff)
	}
}

func waitExtBackoff(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func nextExtBackoff(cur, maxDur time.Duration) time.Duration {
	if cur <= 0 {
		return defaultExtInitialBackoff
	}
	next := cur * 2
	if next > maxDur {
		return maxDur
	}
	return next
}
