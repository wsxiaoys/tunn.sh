package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/env"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/winconsole"
)

const (
	exposeStateStarting     = "starting"
	exposeStateConnected    = "connected"
	exposeStateReconnecting = "reconnecting"
	exposeStateError        = "error"
	exposeStateStopped      = "stopped"

	defaultExposeInitialBackoff = 1 * time.Second
	defaultExposeMaxBackoff     = 30 * time.Second
	defaultExposeHealthyReset   = 30 * time.Second
	defaultExposeStopWait       = 3 * time.Second
	exposeRoomListTimeout       = 10 * time.Second

	exposeErrConflict    = "conflict"
	exposeErrRestricted  = "restricted"
	exposeErrDisabled    = "disabled"
	exposeErrInvalidName = "invalid_name"
	exposeErrRevoked     = "revoked"
	exposeErrNetwork     = "network"
)

func isDeterministicExposeError(code string) bool {
	switch code {
	case exposeErrConflict, exposeErrRestricted, exposeErrDisabled, exposeErrInvalidName:
		return true
	default:
		return false
	}
}

// exposeStatus is the live runtime status of a single expose rule returned over
// LocalAPI (`GET /v1/expose`, `POST /v1/expose/add`, `GET /v1/status`).
// Plaintext Basic Auth credentials are NEVER included — only HasAuth.
type exposeStatus struct {
	Name          string     `json:"name,omitempty"`
	Target        string     `json:"target"`
	URL           string     `json:"url,omitempty"`
	State         string     `json:"state"`
	PreserveHost  bool       `json:"preserve_host,omitempty"`
	HasAuth       bool       `json:"has_auth,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
	ErrorCode     string     `json:"error_code,omitempty"`
	ConflictOwner string     `json:"conflict_owner,omitempty"`
	Since         *time.Time `json:"since,omitempty"`
	Restarts      int        `json:"restarts"`
}

// stoppedExposeStatuses maps persisted expose rules to stopped exposeStatus
// entries. Returns nil when rules is empty so omitempty fields stay omitted.
func stoppedExposeStatuses(rules []prefs.ExposeRule) []exposeStatus {
	if len(rules) == 0 {
		return nil
	}
	out := make([]exposeStatus, 0, len(rules))
	for _, r := range rules {
		out = append(out, exposeStatus{
			Name:         r.Name,
			Target:       r.Target,
			State:        exposeStateStopped,
			PreserveHost: r.PreserveHost,
			HasAuth:      r.Auth != "",
		})
	}
	return out
}

// exposeRoomRoute is one active expose route reported by `ssh expose@tunn.sh ls --json`.
type exposeRoomRoute struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	Owner     string `json:"owner,omitempty"`
	OwnerKind string `json:"owner_kind,omitempty"`
	Since     string `json:"since,omitempty"`
}

// exposeListResp is the JSON envelope for `GET /v1/expose` and `tunn expose ls --json`.
type exposeListResp struct {
	Rules      []exposeStatus    `json:"rules"`
	RoomRoutes []exposeRoomRoute `json:"room_routes,omitempty"`
}

// exposeProcess abstracts one running `ssh -R` subprocess for unit testing.
type exposeProcess interface {
	Stdout() io.Reader
	Stderr() io.Reader
	Wait() error
}

// exposeRunSpec describes one `ssh -R` attempt constructed by the supervisor.
type exposeRunSpec struct {
	Rule     prefs.ExposeRule
	Relay    string
	SSHBin   string
	Args     []string
	Fallback bool
}

// exposeStarter starts one `ssh -R` attempt under ctx.
type exposeStarter func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error)

type osExposeProcess struct {
	stdout io.ReadCloser
	stderr io.ReadCloser
	waitCh chan error
}

func (p *osExposeProcess) Stdout() io.Reader { return p.stdout }
func (p *osExposeProcess) Stderr() io.Reader { return p.stderr }
func (p *osExposeProcess) Wait() error       { return <-p.waitCh }

func startOSExposeProcess(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
	cmd := exec.CommandContext(ctx, spec.SSHBin, spec.Args...)
	ep := prepareExposeProc(cmd)
	winconsole.HideWindow(cmd)
	cmd.Stdin = nil
	stdoutR, stdoutW := io.Pipe()
	stderrR, stderrW := io.Pipe()
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	if err := cmd.Start(); err != nil {
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		return nil, err
	}
	ep.Attach()
	waitCh := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		ep.Finish()
		_ = stdoutW.Close()
		_ = stderrW.Close()
		waitCh <- err
	}()
	return &osExposeProcess{stdout: stdoutR, stderr: stderrR, waitCh: waitCh}, nil
}

// exposeSupervisorConfig configures an exposeSupervisor. Zero/nil fields take
// production defaults.
type exposeSupervisorConfig struct {
	Relay         func() string
	DataDir       func() string
	SSH           func() []string
	Log           io.Writer
	Foreground    bool
	ForegroundOut io.Writer
	ForegroundErr io.Writer
	OnRevoked     func(name string)

	Start          exposeStarter
	Netmon         func(ctx context.Context) (<-chan netmon.Change, func())
	ResolveSSH     func(ctx context.Context, sshCmd []string) []string
	SSH443Policy   func(dataDir string) string
	SSH443URL      func(relay string) (string, bool)
	Executable     func() (string, error)
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	HealthyReset   time.Duration
	StopWait       time.Duration
}

func (c exposeSupervisorConfig) withDefaults() exposeSupervisorConfig {
	if c.Relay == nil {
		c.Relay = func() string {
			p, _ := prefs.Load(env.DataDir())
			return p.EffectiveRelay()
		}
	}
	if c.DataDir == nil {
		c.DataDir = env.DataDir
	}
	if c.SSH == nil {
		c.SSH = func() []string { return strings.Fields(os.Getenv("TUNN_SSH")) }
	}
	if c.Log == nil {
		c.Log = io.Discard
	}
	if c.Start == nil {
		c.Start = startOSExposeProcess
	}
	if c.Netmon == nil {
		c.Netmon = netmon.Subscribe
	}
	if c.ResolveSSH == nil {
		c.ResolveSSH = func(ctx context.Context, sshCmd []string) []string {
			return sshresolve.ResolveTargetSSH(ctx, sshCmd, "")
		}
	}
	if c.SSH443Policy == nil {
		c.SSH443Policy = ssh443.SSH443ModeForDir
	}
	if c.SSH443URL == nil {
		c.SSH443URL = ssh443.SSH443URL
	}
	if c.Executable == nil {
		c.Executable = os.Executable
	}
	if c.InitialBackoff <= 0 {
		c.InitialBackoff = defaultExposeInitialBackoff
	}
	if c.MaxBackoff <= 0 {
		c.MaxBackoff = defaultExposeMaxBackoff
	}
	if c.HealthyReset <= 0 {
		c.HealthyReset = defaultExposeHealthyReset
	}
	if c.StopWait <= 0 {
		c.StopWait = defaultExposeStopWait
	}
	return c
}

// exposeSupervisor manages one independent supervised `ssh -R` worker per
// ExposeRule, sharing a single netmon subscription for wake/roam fast reconnect.
type exposeSupervisor struct {
	cfg    exposeSupervisorConfig
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	closed  bool
	workers map[string]*exposeWorker

	netmonOnce sync.Once
	netmonDone chan struct{}
}

func newExposeSupervisor(parentCtx context.Context, cfg exposeSupervisorConfig) *exposeSupervisor {
	cfg = cfg.withDefaults()
	ctx, cancel := context.WithCancel(parentCtx)
	return &exposeSupervisor{
		cfg:     cfg,
		ctx:     ctx,
		cancel:  cancel,
		workers: make(map[string]*exposeWorker),
	}
}

func (s *exposeSupervisor) ensureNetmonLocked() {
	s.netmonOnce.Do(func() {
		done := make(chan struct{})
		s.netmonDone = done
		changes, unsub := s.cfg.Netmon(s.ctx)
		go func() {
			defer close(done)
			if unsub != nil {
				defer unsub()
			}
			if changes == nil {
				<-s.ctx.Done()
				return
			}
			for {
				select {
				case <-s.ctx.Done():
					return
				case ch, ok := <-changes:
					if !ok {
						return
					}
					s.broadcastNetChange(ch)
				}
			}
		}()
	})
}

func (s *exposeSupervisor) broadcastNetChange(ch netmon.Change) {
	s.mu.Lock()
	workers := make([]*exposeWorker, 0, len(s.workers))
	for _, w := range s.workers {
		workers = append(workers, w)
	}
	s.mu.Unlock()
	for _, w := range workers {
		w.notifyNetChange(ch)
	}
}

// Sync reconciles active workers to match rules. Workers whose config is
// unchanged are kept undisturbed; removed rules are stopped; new or updated
// rules are started.
func (s *exposeSupervisor) Sync(rules []prefs.ExposeRule) {
	desired := make(map[string]prefs.ExposeRule, len(rules))
	for _, r := range rules {
		norm, err := prefs.NormalizeExposeRule(r)
		if err != nil {
			continue
		}
		desired[norm.Name] = norm
	}

	curRelay := strings.TrimSpace(s.cfg.Relay())
	var toStop []*exposeWorker
	s.mu.Lock()
	if s.closed || s.ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	for name, w := range s.workers {
		want, ok := desired[name]
		if !ok || !w.matches(want, curRelay) {
			delete(s.workers, name)
			toStop = append(toStop, w)
		}
	}
	s.mu.Unlock()

	s.stopWorkers(toStop)

	for _, r := range desired {
		s.Upsert(r)
	}
}

// Upsert starts a worker for rule or replaces an existing worker with the same
// Name if its configuration changed (or if it is currently in error/reconnecting
// state). Sibling workers for other names are never touched.
func (s *exposeSupervisor) Upsert(rule prefs.ExposeRule) *exposeWorker {
	norm, err := prefs.NormalizeExposeRule(rule)
	if err != nil {
		return nil
	}

	for {
		curRelay := strings.TrimSpace(s.cfg.Relay())
		s.mu.Lock()
		if s.closed || s.ctx.Err() != nil {
			s.mu.Unlock()
			return nil
		}
		if existing, ok := s.workers[norm.Name]; ok {
			st := existing.snapshot()
			if existing.matches(norm, curRelay) && (st.State == exposeStateConnected || st.State == exposeStateStarting) {
				s.mu.Unlock()
				return existing
			}
			delete(s.workers, norm.Name)
			s.mu.Unlock()
			s.stopWorkers([]*exposeWorker{existing})
			continue
		}
		s.ensureNetmonLocked()
		w := newExposeWorker(s, s.ctx, norm, curRelay, s.cfg)
		s.workers[norm.Name] = w
		s.mu.Unlock()

		go w.run()
		return w
	}
}

// Remove stops and removes the worker for name (trimmed, lowercased), waiting
// briefly for its ssh child to exit. Sibling workers are untouched.
func (s *exposeSupervisor) Remove(name string) bool {
	key := strings.ToLower(strings.TrimSpace(name))
	s.mu.Lock()
	w, ok := s.workers[key]
	if ok {
		delete(s.workers, key)
	}
	s.mu.Unlock()
	if !ok {
		return false
	}
	s.stopWorkers([]*exposeWorker{w})
	return true
}

// RemoveAll stops and removes all active expose workers.
func (s *exposeSupervisor) RemoveAll() int {
	s.mu.Lock()
	all := make([]*exposeWorker, 0, len(s.workers))
	for name, w := range s.workers {
		all = append(all, w)
		delete(s.workers, name)
	}
	s.mu.Unlock()
	s.stopWorkers(all)
	return len(all)
}

// StopAll terminates all workers and stops the supervisor's netmon listener.
func (s *exposeSupervisor) StopAll() {
	s.mu.Lock()
	s.closed = true
	all := make([]*exposeWorker, 0, len(s.workers))
	for name, w := range s.workers {
		all = append(all, w)
		delete(s.workers, name)
	}
	netDone := s.netmonDone
	s.mu.Unlock()

	s.cancel()
	s.stopWorkers(all)
	if netDone != nil {
		select {
		case <-netDone:
		case <-time.After(s.cfg.StopWait):
		}
	}
}

func (s *exposeSupervisor) stopWorkers(workers []*exposeWorker) {
	if len(workers) == 0 {
		return
	}
	for _, w := range workers {
		w.stop()
	}
	deadline := time.NewTimer(s.cfg.StopWait)
	defer deadline.Stop()
	for _, w := range workers {
		select {
		case <-w.done:
		case <-deadline.C:
			return
		}
	}
}

func (s *exposeSupervisor) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed || s.ctx.Err() != nil
}

func (s *exposeSupervisor) ruleByName(name string) (prefs.ExposeRule, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.workers[key]
	if !ok {
		return prefs.ExposeRule{}, false
	}
	return w.rule, true
}

func (s *exposeSupervisor) isCurrentWorker(name string, w *exposeWorker) bool {
	key := strings.ToLower(strings.TrimSpace(name))
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.workers[key] == w
}

func (s *exposeSupervisor) detachWorker(w *exposeWorker) bool {
	if s == nil || w == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.workers[w.rule.Name]; ok && cur == w {
		delete(s.workers, w.rule.Name)
		return true
	}
	return false
}

func (s *exposeSupervisor) removeIfCurrent(name string, w *exposeWorker) bool {
	key := strings.ToLower(strings.TrimSpace(name))
	s.mu.Lock()
	cur, ok := s.workers[key]
	if ok && cur == w {
		delete(s.workers, key)
	} else {
		ok = false
	}
	s.mu.Unlock()
	if !ok {
		return false
	}
	s.stopWorkers([]*exposeWorker{cur})
	return true
}

// Count returns the number of active managed expose rules.
func (s *exposeSupervisor) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.workers)
}

// List returns live statuses for all active workers in deterministic order
// (alphabetical by Name). Returns nil when empty.
func (s *exposeSupervisor) List() []exposeStatus {
	s.mu.Lock()
	if len(s.workers) == 0 {
		s.mu.Unlock()
		return nil
	}
	workers := make([]*exposeWorker, 0, len(s.workers))
	for _, w := range s.workers {
		workers = append(workers, w)
	}
	s.mu.Unlock()

	out := make([]exposeStatus, 0, len(workers))
	for _, w := range workers {
		out = append(out, w.snapshot())
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

// Get returns the current status for name, if present.
func (s *exposeSupervisor) Get(name string) (exposeStatus, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	s.mu.Lock()
	w, ok := s.workers[key]
	s.mu.Unlock()
	if !ok {
		return exposeStatus{}, false
	}
	return w.snapshot(), true
}

// WaitInitial waits up to timeout (or ctx cancellation) for the worker named
// name to either become connected with a URL or surface an initial error.
func (s *exposeSupervisor) WaitInitial(ctx context.Context, name string, timeout time.Duration) (exposeStatus, bool) {
	key := strings.ToLower(strings.TrimSpace(name))
	s.mu.Lock()
	w, ok := s.workers[key]
	s.mu.Unlock()
	if !ok {
		return exposeStatus{}, false
	}
	return w.waitInitial(ctx, timeout), true
}

// exposeWorker supervises one `ssh -R` subprocess for a single ExposeRule.
type exposeWorker struct {
	sup    *exposeSupervisor
	rule   prefs.ExposeRule
	cfg    exposeSupervisorConfig
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	netCh  chan netmon.Change

	mu            sync.Mutex
	relay         string
	state         string
	url           string
	lastError     string
	errorCode     string
	conflictOwner string
	since         *time.Time
	restarts      int
	firstSettled  bool
	notifyCh      chan struct{}
}

func newExposeWorker(sup *exposeSupervisor, parentCtx context.Context, rule prefs.ExposeRule, relay string, cfg exposeSupervisorConfig) *exposeWorker {
	ctx, cancel := context.WithCancel(parentCtx)
	return &exposeWorker{
		sup:      sup,
		rule:     rule,
		cfg:      cfg,
		ctx:      ctx,
		cancel:   cancel,
		done:     make(chan struct{}),
		netCh:    make(chan netmon.Change, 1),
		relay:    strings.TrimSpace(relay),
		state:    exposeStateStarting,
		notifyCh: make(chan struct{}),
	}
}

func (w *exposeWorker) activeRelay() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.relay
}

func (w *exposeWorker) matches(rule prefs.ExposeRule, relay string) bool {
	return w.rule == rule && w.activeRelay() == relay
}

func (w *exposeWorker) label() string {
	return w.rule.Name
}

func (w *exposeWorker) stop() {
	w.cancel()
}

func (w *exposeWorker) notifyNetChange(ch netmon.Change) {
	select {
	case w.netCh <- ch:
	default:
		// Replace any unread stale event with the latest one.
		select {
		case <-w.netCh:
		default:
		}
		select {
		case w.netCh <- ch:
		default:
		}
	}
}

func (w *exposeWorker) snapshot() exposeStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	var sinceCopy *time.Time
	if w.since != nil {
		t := *w.since
		sinceCopy = &t
	}
	return exposeStatus{
		Name:          w.rule.Name,
		Target:        w.rule.Target,
		URL:           w.url,
		State:         w.state,
		PreserveHost:  w.rule.PreserveHost,
		HasAuth:       w.rule.Auth != "",
		LastError:     w.lastError,
		ErrorCode:     w.errorCode,
		ConflictOwner: w.conflictOwner,
		Since:         sinceCopy,
		Restarts:      w.restarts,
	}
}

func (w *exposeWorker) broadcastLocked() {
	close(w.notifyCh)
	w.notifyCh = make(chan struct{})
}

func (w *exposeWorker) waitInitial(ctx context.Context, timeout time.Duration) exposeStatus {
	if timeout <= 0 {
		return w.snapshot()
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		w.mu.Lock()
		settled := (w.state == exposeStateConnected && w.url != "") || w.state == exposeStateError || (w.firstSettled && w.lastError != "")
		ch := w.notifyCh
		w.mu.Unlock()
		if settled {
			return w.snapshot()
		}
		select {
		case <-ch:
		case <-w.done:
			return w.snapshot()
		case <-timer.C:
			return w.snapshot()
		case <-ctx.Done():
			return w.snapshot()
		}
	}
}

func (w *exposeWorker) logf(format string, args ...any) {
	msg := redactExposeText(fmt.Sprintf(format, args...), w.rule.Auth)
	fmt.Fprintf(w.cfg.Log, "expose(%s): %s\n", w.label(), strings.TrimRight(msg, "\r\n"))
}

func (w *exposeWorker) resetSSH443(relay string) (useFallback, triedFallback bool) {
	mode := w.cfg.SSH443Policy(w.cfg.DataDir())
	_, applies := w.cfg.SSH443URL(relay)
	if mode == "always" && applies {
		return true, true
	}
	return false, false
}

func (w *exposeWorker) run() {
	defer close(w.done)

	initBackoff := w.cfg.InitialBackoff
	backoff := initBackoff
	relay := w.cfg.Relay()
	useFallback, triedFallback := w.resetSSH443(relay)
	attemptNum := 0

	for {
		if w.ctx.Err() != nil {
			return
		}
		// Drain any stale netmon event queued before this attempt starts.
		select {
		case <-w.netCh:
		default:
		}

		relay = strings.TrimSpace(w.cfg.Relay())
		w.mu.Lock()
		w.relay = relay
		w.mu.Unlock()
		sshCmd := w.cfg.ResolveSSH(w.ctx, w.cfg.SSH())
		spec := buildExposeSSHSpec(w.rule, relay, sshCmd, useFallback, w.cfg.SSH443URL, w.cfg.Executable)

		if attemptNum > 0 {
			w.mu.Lock()
			w.restarts++
			w.mu.Unlock()
		}
		attemptNum++

		w.logf("starting %s %s", spec.SSHBin, strings.Join(redactExposeArgs(spec.Args), " "))

		startTime := time.Now()
		res := w.runAttempt(spec)

		if w.ctx.Err() != nil {
			return
		}

		if res.netTriggered {
			w.logf("reconnecting immediately after network change (%s)", res.netReason)
			w.mu.Lock()
			w.state = exposeStateReconnecting
			w.url = ""
			w.since = nil
			w.lastError = ""
			w.errorCode = ""
			w.conflictOwner = ""
			w.broadcastLocked()
			w.mu.Unlock()
			backoff = initBackoff
			useFallback, triedFallback = w.resetSSH443(relay)
			continue
		}

		// Remote revoke: stop reconnecting and notify the supervisor owner so
		// prefs.json is cleaned without disturbing node/device subsystems.
		if res.errCode == exposeErrRevoked {
			w.mu.Lock()
			w.state = exposeStateError
			w.url = ""
			w.since = nil
			w.lastError = res.errMsg
			w.errorCode = exposeErrRevoked
			w.conflictOwner = ""
			w.firstSettled = true
			w.broadcastLocked()
			w.mu.Unlock()
			w.logf("revoked (%s); stopping reconnect loop", res.errMsg)
			if w.cfg.Foreground && w.cfg.ForegroundErr != nil {
				fmt.Fprintf(w.cfg.ForegroundErr, "tunn.sh: expose: %s\n", res.errMsg)
			}
			w.sup.detachWorker(w)
			if w.cfg.OnRevoked != nil {
				go w.cfg.OnRevoked(w.rule.Name)
			}
			return
		}

		// Direct :22 failure before connecting in auto mode -> immediate :443 fallback
		// unless the server itself rejected auth/forward/disabled/restricted.
		if !res.connected && !res.nonRetryable {
			mode := w.cfg.SSH443Policy(w.cfg.DataDir())
			_, applies := w.cfg.SSH443URL(relay)
			if mode == "auto" && !triedFallback && applies {
				triedFallback = true
				useFallback = true
				w.logf("could not reach %s over :22 (%s); retrying over :443", relay, res.errMsg)
				continue
			}
		}

		if res.connected && time.Since(startTime) >= w.cfg.HealthyReset {
			backoff = initBackoff
		}

		nextState := exposeStateReconnecting
		if res.nonRetryable {
			nextState = exposeStateError
		}
		w.mu.Lock()
		w.state = nextState
		w.url = ""
		w.since = nil
		w.lastError = res.errMsg
		w.errorCode = res.errCode
		w.conflictOwner = res.conflictOwner
		w.firstSettled = true
		w.broadcastLocked()
		w.mu.Unlock()

		// In foreground mode, exit immediately on permanent server refusals
		// (disabled, restricted, auth, invalid) rather than looping silently.
		if w.cfg.Foreground && res.nonRetryable && res.errCode != exposeErrConflict {
			if w.cfg.ForegroundErr != nil {
				fmt.Fprintf(w.cfg.ForegroundErr, "tunn.sh: expose: %s\n", res.errMsg)
			}
			return
		}

		w.logf("%s (%s); retrying in %s", nextState, res.errMsg, backoff)
		if w.cfg.Foreground && w.cfg.ForegroundErr != nil {
			fmt.Fprintf(w.cfg.ForegroundErr, "tunn.sh: expose: %s (%s); retrying in %s\n", nextState, res.errMsg, backoff)
		}

		// Sleep for backoff, waking early on netmon event or cancellation.
		timer := time.NewTimer(backoff)
		wokeByNet := false
		select {
		case <-w.ctx.Done():
			timer.Stop()
			return
		case ch := <-w.netCh:
			timer.Stop()
			wokeByNet = true
			w.logf("network changed (%s); reconnecting now", ch.Reason)
		case <-timer.C:
		}

		if wokeByNet {
			backoff = initBackoff
			useFallback, triedFallback = w.resetSSH443(w.cfg.Relay())
		} else {
			backoff *= 2
			if backoff > w.cfg.MaxBackoff {
				backoff = w.cfg.MaxBackoff
			}
			useFallback, triedFallback = w.resetSSH443(w.cfg.Relay())
		}
	}
}

type exposeAttemptResult struct {
	connected     bool
	nonRetryable  bool
	errCode       string
	errMsg        string
	conflictOwner string
	netTriggered  bool
	netReason     netmon.Reason
}

func (w *exposeWorker) runAttempt(spec exposeRunSpec) exposeAttemptResult {
	attemptCtx, attemptCancel := context.WithCancel(w.ctx)
	defer attemptCancel()

	proc, err := w.cfg.Start(attemptCtx, spec)
	if err != nil {
		msg := redactExposeText(err.Error(), w.rule.Auth)
		return exposeAttemptResult{errMsg: msg}
	}

	attemptDone := make(chan struct{})
	var netTriggered atomic.Bool
	var netReason atomic.Value
	go func() {
		select {
		case <-attemptDone:
		case <-attemptCtx.Done():
		case ch := <-w.netCh:
			netReason.Store(ch.Reason)
			netTriggered.Store(true)
			attemptCancel()
		}
	}()

	var connected atomic.Bool
	var stderrMu sync.Mutex
	var stderrLines []string

	var wg sync.WaitGroup
	if stdout := proc.Stdout(); stdout != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c, ok := stdout.(io.Closer); ok {
				defer c.Close()
			}
			sc := bufio.NewScanner(stdout)
			sc.Buffer(make([]byte, 0, 16*1024), 256*1024)
			for sc.Scan() {
				line := redactExposeText(sc.Text(), w.rule.Auth)
				if u := parseExposeURL(line); u != "" {
					now := time.Now()
					connected.Store(true)
					w.mu.Lock()
					w.state = exposeStateConnected
					w.url = u
					w.since = &now
					w.lastError = ""
					w.errorCode = ""
					w.conflictOwner = ""
					w.firstSettled = true
					w.broadcastLocked()
					w.mu.Unlock()
				}
				if trimmed := strings.TrimSpace(line); trimmed != "" {
					w.logf("%s", trimmed)
				}
				if w.cfg.Foreground && w.cfg.ForegroundOut != nil {
					fmt.Fprintln(w.cfg.ForegroundOut, line)
				}
			}
		}()
	}

	if stderr := proc.Stderr(); stderr != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c, ok := stderr.(io.Closer); ok {
				defer c.Close()
			}
			sc := bufio.NewScanner(stderr)
			sc.Buffer(make([]byte, 0, 16*1024), 256*1024)
			for sc.Scan() {
				line := redactExposeText(strings.TrimSpace(sc.Text()), w.rule.Auth)
				if line == "" {
					continue
				}
				stderrMu.Lock()
				if len(stderrLines) < 32 {
					stderrLines = append(stderrLines, line)
				}
				stderrMu.Unlock()
				w.logf("%s", line)
				if w.cfg.Foreground && w.cfg.ForegroundErr != nil {
					fmt.Fprintln(w.cfg.ForegroundErr, line)
				}
			}
		}()
	}

	wg.Wait()
	waitErr := proc.Wait()
	close(attemptDone)

	if netTriggered.Load() {
		reason, _ := netReason.Load().(netmon.Reason)
		return exposeAttemptResult{
			connected:    connected.Load(),
			netTriggered: true,
			netReason:    reason,
		}
	}

	stderrMu.Lock()
	captured := append([]string(nil), stderrLines...)
	stderrMu.Unlock()

	code, msg, conflictOwner, nonRetryable := classifyExposeError(captured, waitErr, w.rule.Auth)
	return exposeAttemptResult{
		connected:     connected.Load(),
		nonRetryable:  nonRetryable,
		errCode:       code,
		errMsg:        msg,
		conflictOwner: conflictOwner,
	}
}

// buildExposeBaseSSHArgs builds the shared OpenSSH prefix for expose@ relay
// invocations, placing extraOpts immediately after BatchMode=yes followed by
// proxyArgs.
func buildExposeBaseSSHArgs(
	relay string,
	sshCmd []string,
	proxyArgs []string,
	extraOpts ...string,
) (sshBin, host string, args []string) {
	sshBin = "ssh"
	if len(sshCmd) > 0 {
		sshBin = sshCmd[0]
		if len(sshCmd) > 1 {
			args = append(args, sshCmd[1:]...)
		}
	}
	host, port := ssh443.SplitRelay(relay)
	if host == "" {
		host = prefs.DefaultRelay
	}
	args = append(args, "-T", "-o", "BatchMode=yes")
	args = append(args, extraOpts...)
	args = append(args, proxyArgs...)
	if port != "" {
		args = append(args, "-p", port)
	}
	return sshBin, host, args
}

// buildExposeSSHSpec builds the stock OpenSSH invocation for one ExposeRule.
func buildExposeSSHSpec(
	rule prefs.ExposeRule,
	relay string,
	sshCmd []string,
	fallback bool,
	ssh443URLFn func(string) (string, bool),
	exeFn func() (string, error),
) exposeRunSpec {
	proxyArgs := []string{"-o", "ProxyCommand=none"}
	if fallback {
		proxyArgs = []string{"-o", "ProxyCommand=" + exposeSSH443ProxyCommand(sshCmd, relay, ssh443URLFn, exeFn)}
	}
	sshBin, host, args := buildExposeBaseSSHArgs(
		relay, sshCmd, proxyArgs,
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
	)
	args = append(args, "-R", rule.Name+":80:"+rule.Target, "expose@"+host)

	if rule.PreserveHost || rule.Auth != "" {
		args = append(args, "--")
		if rule.PreserveHost {
			args = append(args, "--preserve-host")
		}
		if rule.Auth != "" {
			args = append(args, "--auth", quoteRemoteArg(rule.Auth))
		}
	}

	return exposeRunSpec{
		Rule:     rule,
		Relay:    relay,
		SSHBin:   sshBin,
		Args:     args,
		Fallback: fallback,
	}
}

func exposeSSH443ProxyCommand(
	sshCmd []string,
	relay string,
	ssh443URLFn func(string) (string, bool),
	exeFn func() (string, error),
) string {
	pc, _ := ssh443.ResolveProxyCommand(ssh443.ProxyCommandOptions{
		Mode:       "always",
		Relay:      relay,
		ConfigHost: sshresolve.DefaultTargetProbeHost,
		SSH:        sshCmd,
		ForceURL:   true,
		URLFn:      ssh443URLFn,
		ExeFn:      exeFn,
	})
	return pc
}

// quoteRemoteArg POSIX-quotes s when it contains whitespace or shell quote
// characters so charm.land/ssh's shlex command parser recovers s verbatim.
func quoteRemoteArg(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"\\") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// parseExposeURL extracts an assigned public URL from an `expose@` banner line
// (e.g. "  https://<label>.expose.example.com").
func parseExposeURL(line string) string {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "https://") && !strings.HasPrefix(trimmed, "http://") {
		return ""
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

// redactExposeArgs returns a copy of args with any `--auth` credential password
// redacted so it is safe to log.
func redactExposeArgs(args []string) []string {
	out := make([]string, len(args))
	copy(out, args)
	for i := 0; i < len(out); i++ {
		switch {
		case out[i] == "--auth" && i+1 < len(out):
			out[i+1] = redactAuthValue(out[i+1])
			i++
		case strings.HasPrefix(out[i], "--auth="):
			val := strings.TrimPrefix(out[i], "--auth=")
			out[i] = "--auth=" + redactAuthValue(val)
		}
	}
	return out
}

func redactAuthValue(val string) string {
	raw := strings.Trim(val, "'")
	if user, _, ok := strings.Cut(raw, ":"); ok && user != "" {
		return user + ":<redacted>"
	}
	return "<redacted>"
}

// redactExposeText removes plaintext basic-auth passwords from log lines and
// error messages.
func redactExposeText(s, auth string) string {
	if s == "" || auth == "" {
		return s
	}
	user, pass, ok := strings.Cut(auth, ":")
	replacement := "<redacted>"
	if ok && user != "" {
		replacement = user + ":<redacted>"
	}
	quoted := quoteRemoteArg(auth)
	if quoted != auth {
		s = strings.ReplaceAll(s, quoted, replacement)
	}
	s = strings.ReplaceAll(s, auth, replacement)
	if ok && len(pass) >= 4 {
		s = strings.ReplaceAll(s, pass, "<redacted>")
	}
	return s
}

func extractExposeConflictOwner(line string) string {
	const marker = "already exposed by "
	low := strings.ToLower(line)
	idx := strings.Index(low, marker)
	if idx < 0 {
		return ""
	}
	rest := line[idx+len(marker):]
	q1 := strings.IndexByte(rest, '"')
	if q1 < 0 {
		return ""
	}
	rest = rest[q1+1:]
	q2 := strings.IndexByte(rest, '"')
	if q2 <= 0 {
		return ""
	}
	return rest[:q2]
}

func classifyExposeError(stderrLines []string, waitErr error, auth string) (code, msg, conflictOwner string, nonRetryable bool) {
	// Pass 1: prefer explicit server diagnostics over generic OpenSSH forward warnings.
	for _, line := range stderrLines {
		low := strings.ToLower(line)
		switch {
		case strings.Contains(low, "tunn.sh: expose ") && (strings.Contains(low, " revoked by ") || strings.HasSuffix(low, " revoked")):
			return exposeErrRevoked, line, "", true
		case strings.Contains(low, "already exposed by "):
			return exposeErrConflict, line, extractExposeConflictOwner(line), true
		case strings.Contains(low, "route name already in use"):
			return exposeErrConflict, line, "", true
		case strings.Contains(low, "public expose is disabled"):
			return exposeErrDisabled, line, "", true
		case strings.Contains(low, "restricted nodes cannot expose"):
			return exposeErrRestricted, line, "", true
		case strings.Contains(low, "invalid bind name"):
			return exposeErrInvalidName, line, "", true
		case strings.Contains(low, "not in a room"), strings.Contains(low, "permission denied"):
			return exposeErrRestricted, line, "", true
		case strings.Contains(low, "unknown argument"), strings.Contains(low, "must be in non-empty"):
			return exposeErrInvalidName, line, "", true
		}
	}
	// Pass 2: fallback for legacy servers that only trigger OpenSSH's generic warning.
	for _, line := range stderrLines {
		low := strings.ToLower(line)
		if strings.Contains(low, "remote port forwarding failed") {
			return exposeErrConflict, line + " (route conflict, restricted key, or expose disabled on server)", "", true
		}
	}
	if len(stderrLines) > 0 {
		return exposeErrNetwork, stderrLines[len(stderrLines)-1], "", false
	}
	if waitErr != nil {
		if errors.Is(waitErr, context.Canceled) {
			return "", "cancelled", "", false
		}
		return exposeErrNetwork, redactExposeText(waitErr.Error(), auth), "", false
	}
	return exposeErrNetwork, "ssh exited", "", false
}

// buildExposeListSSHArgs builds the OpenSSH invocation for
// `ssh expose@<relay> ls --json` using cli.TargetProxyCommandArgs (Happy
// Eyeballs _ssh443 --tcp in auto, direct _ssh443 in always, ProxyCommand=none
// in off). ControlMaster is intentionally omitted because expose@ uses a
// distinct SSH username from the default relay ControlMaster socket.
func buildExposeListSSHArgs(
	ctx context.Context,
	relay string,
	sshCmd []string,
) (sshBin string, args []string) {
	relay = strings.TrimSpace(relay)
	host, port := ssh443.SplitRelay(relay)
	if host == "" {
		host = prefs.DefaultRelay
		if port != "" {
			relay = net.JoinHostPort(host, port)
		} else {
			relay = host
		}
	}
	sshBin, host, args = buildExposeBaseSSHArgs(
		relay, sshCmd, cli.TargetProxyCommandArgs(ctx, relay, sshCmd),
		"-o", "ConnectTimeout=5",
	)
	args = append(args, "expose@"+host, "ls", "--json")
	return sshBin, args
}

// defaultFetchRoomExposes queries `ssh expose@<relay> ls --json` in a single
// SSH invocation using Host *.tunn identity resolution and
// cli.TargetProxyCommandArgs (without ControlMaster, since expose@ uses a
// distinct SSH username).
func defaultFetchRoomExposes(ctx context.Context, relay string) ([]exposeRoomRoute, error) {
	dataDir := env.DataDir()
	relay = strings.TrimSpace(relay)
	if relay == "" {
		p, _ := prefs.Load(dataDir)
		relay = p.EffectiveRelay()
	}
	fetchCtx, cancel := context.WithTimeout(ctx, exposeRoomListTimeout)
	defer cancel()

	sshCmd := sshresolve.ResolveTargetSSH(fetchCtx, strings.Fields(os.Getenv("TUNN_SSH")), "")
	bin, args := buildExposeListSSHArgs(fetchCtx, relay, sshCmd)
	cmd := exec.CommandContext(fetchCtx, bin, args...)
	cmd.Env = env.SubprocessEnv()
	winconsole.HideWindow(cmd)
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf
	out, err := cmd.Output()
	if err != nil {
		if stderrMsg := strings.TrimSpace(stderrBuf.String()); stderrMsg != "" {
			// Return the first meaningful stderr line.
			firstLine := stderrMsg
			if i := strings.IndexByte(firstLine, '\n'); i >= 0 {
				firstLine = strings.TrimSpace(firstLine[:i])
			}
			return nil, errors.New(firstLine)
		}
		return nil, err
	}
	var payload struct {
		Room   string            `json:"room"`
		Domain string            `json:"domain"`
		Routes []exposeRoomRoute `json:"routes"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &payload); err != nil {
		return nil, fmt.Errorf("invalid server response: %w", err)
	}
	return payload.Routes, nil
}
