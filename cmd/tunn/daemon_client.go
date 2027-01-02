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
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/selfupdate"
)

// daemonSockPath returns the unified local daemon's 0600 control socket path
// ($TUNN_STATE/daemon.sock).
func daemonSockPath() string {
	return filepath.Join(env.StateDir(), "daemon.sock")
}

// daemonLogFilePath returns the unified local daemon's rotating log file path
// ($TUNN_STATE/daemon.log).
func daemonLogFilePath() string {
	return filepath.Join(env.StateDir(), "daemon.log")
}

// daemonClient talks HTTP over the unified daemon's 0600 Unix control socket.
type daemonClient struct {
	sockPath string
}

func newDaemonClient(sockPath string) *daemonClient {
	if sockPath == "" {
		sockPath = daemonSockPath()
	}
	return &daemonClient{sockPath: sockPath}
}

func (c *daemonClient) httpClient(timeout time.Duration) *http.Client {
	sock := c.sockPath
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sock)
			},
			DisableKeepAlives: true,
		},
	}
}

func (c *daemonClient) fetchStatus() ([]byte, bool) {
	if c.sockPath == "" {
		return nil, false
	}
	if _, err := os.Stat(c.sockPath); err != nil {
		return nil, false
	}
	client := c.httpClient(upProbeTimeout)
	resp, err := client.Get("http://daemon/v1/status")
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

func (c *daemonClient) probe() bool {
	_, ok := c.fetchStatus()
	return ok
}

// matchesBinary reports whether a daemon is answering on daemon.sock AND its
// startup binary SHA-256 matches bin on disk.
func (c *daemonClient) matchesBinary(bin string) bool {
	raw, ok := c.fetchStatus()
	if !ok {
		return false
	}
	var rep statusReport
	_ = json.Unmarshal(raw, &rep)
	return !daemonBinaryStale(rep.BinarySHA256, bin)
}

func (c *daemonClient) post(ctx context.Context, path string, reqBody any, respOut any) error {
	return c.doJSON(ctx, http.MethodPost, path, reqBody, respOut, 15*time.Second)
}

// daemonHTTPError is returned by daemonClient.doJSON on non-2xx HTTP responses
// so callers can inspect StatusCode (e.g. 409 Conflict from a foreground `-f`
// daemon that does not supervise extensions).
type daemonHTTPError struct {
	StatusCode int
	Message    string
}

func (e *daemonHTTPError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func isDaemonConflict(err error) bool {
	var he *daemonHTTPError
	return errors.As(err, &he) && he.StatusCode == http.StatusConflict
}

func (c *daemonClient) doJSON(ctx context.Context, method, path string, reqBody, respOut any, timeout time.Duration) error {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://daemon"+path, bodyReader)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := c.httpClient(timeout)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errObj struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &errObj) == nil && errObj.Error != "" {
			return &daemonHTTPError{
				StatusCode: resp.StatusCode,
				Message:    errObj.Error,
			}
		}
		msg := strings.TrimSpace(string(raw))
		if msg == "" {
			msg = resp.Status
		}
		return &daemonHTTPError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("%s: %s", path, msg),
		}
	}
	if respOut != nil && len(raw) > 0 {
		return json.Unmarshal(raw, respOut)
	}
	return nil
}

func (c *daemonClient) nodeStart(ctx context.Context) error {
	return c.post(ctx, "/v1/node/start", nil, nil)
}

// subsystemSummary reports which unified-daemon subsystems remain active after
// a stop/remove mutation over daemon.sock.
type subsystemSummary struct {
	RemainingExpose int  `json:"remaining_expose"`
	NodeRunning     bool `json:"node_running"`
	DeviceRunning   bool `json:"device_running"`
	AnyActive       bool `json:"any_active"`
}

func subsystemSummaryFromPrefs(p prefs.Prefs) subsystemSummary {
	remaining := len(p.Expose)
	return subsystemSummary{
		RemainingExpose: remaining,
		NodeRunning:     p.Node.Enabled,
		DeviceRunning:   p.Device.Enabled,
		AnyActive:       remaining > 0 || p.Node.Enabled || p.Device.Enabled,
	}
}

type nodeStopResp struct {
	Running bool `json:"running"`
	subsystemSummary
}

func (c *daemonClient) nodeStop(ctx context.Context) (nodeStopResp, error) {
	var out nodeStopResp
	err := c.post(ctx, "/v1/node/stop", nil, &out)
	return out, err
}

func (c *daemonClient) nodeReload(ctx context.Context) error {
	return c.post(ctx, "/v1/node/reload", nil, nil)
}

type deviceStartResp struct {
	Running    bool   `json:"running"`
	Listen     string `json:"listen,omitempty"`
	ExitListen string `json:"exit_listen,omitempty"`
}

func (c *daemonClient) deviceStart(ctx context.Context) (deviceStartResp, error) {
	var out deviceStartResp
	err := c.post(ctx, "/v1/device/start", nil, &out)
	return out, err
}

type deviceStopResp struct {
	Running  bool     `json:"running"`
	Restored []string `json:"restored,omitempty"`
	Skipped  []string `json:"skipped,omitempty"`
	subsystemSummary
}

func (c *daemonClient) deviceStop(ctx context.Context) (deviceStopResp, error) {
	var out deviceStopResp
	err := c.post(ctx, "/v1/device/stop", nil, &out)
	return out, err
}

func (c *daemonClient) exposeList(ctx context.Context) (exposeListResp, error) {
	var out exposeListResp
	err := c.doJSON(ctx, http.MethodGet, "/v1/expose", nil, &out, 10*time.Second)
	return out, err
}

func (c *daemonClient) exposeAdd(ctx context.Context, req exposeAddReq) (exposeStatus, error) {
	var out exposeStatus
	err := c.doJSON(ctx, http.MethodPost, "/v1/expose/add", req, &out, 20*time.Second)
	return out, err
}

func (c *daemonClient) exposeRemove(ctx context.Context, req exposeRemoveReq) (exposeRemoveResp, error) {
	var out exposeRemoveResp
	err := c.post(ctx, "/v1/expose/remove", req, &out)
	return out, err
}

func (c *daemonClient) shutdown(ctx context.Context) error {
	return c.post(ctx, "/v1/daemon/shutdown", nil, nil)
}

func (c *daemonClient) extStart(ctx context.Context, name string) error {
	return c.post(ctx, "/v1/ext/"+url.PathEscape(name)+"/start", nil, nil)
}

func (c *daemonClient) extStop(ctx context.Context, name string) error {
	return c.post(ctx, "/v1/ext/"+url.PathEscape(name)+"/stop", nil, nil)
}

func (c *daemonClient) extRestart(ctx context.Context, name string) error {
	return c.post(ctx, "/v1/ext/"+url.PathEscape(name)+"/restart", nil, nil)
}

// shutdownAndWait asks the unified daemon to exit and waits, bounded by
// upShutdownWait, until it releases its $state/daemon.pid lock. Callers follow
// up with node.Disconnect's detached-daemon fallback; waiting here keeps that
// fallback from SIGTERMing a daemon that is already shutting down — and, when
// the daemon runs in this very process (the in-process test harness), from
// SIGTERMing the caller itself.
func (c *daemonClient) shutdownAndWait(ctx context.Context) {
	_ = c.shutdown(ctx)
	stateDir := filepath.Dir(c.sockPath)
	deadline := time.Now().Add(upShutdownWait)
	for node.DaemonRunning(stateDir) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
}

func (c *daemonClient) fetchLogs(ctx context.Context, n int, follow bool, source string, w io.Writer) error {
	q := url.Values{}
	q.Set("n", strconv.Itoa(n))
	if source != "" {
		q.Set("source", source)
	}
	if follow {
		q.Set("follow", "1")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://daemon/v1/logs?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	timeout := 10 * time.Second
	if follow {
		timeout = 0
	}
	client := c.httpClient(timeout)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("logs: %s (%s)", resp.Status, strings.TrimSpace(string(raw)))
	}
	if !follow {
		var snap struct {
			Lines []string `json:"lines"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
			return err
		}
		for _, line := range snap.Lines {
			if _, err := io.WriteString(w, line+"\n"); err != nil {
				return err
			}
		}
		return nil
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		if _, err := io.WriteString(w, strings.TrimPrefix(line, "data: ")+"\n"); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

// resolveDaemonBinary returns the installed cached binary path when present,
// falling back to the current executable.
func resolveDaemonBinary(cacheDir, goos string) string {
	bin := filepath.Join(cacheDir, selfupdate.BinaryNameFor(goos))
	if _, err := os.Stat(bin); err == nil {
		return bin
	}
	if exe, err := appDeps.effectiveExecutable()(); err == nil && exe != "" {
		return exe
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		return exe
	}
	return bin
}

// currentExecutableSHA256 returns the hex-encoded SHA-256 digest of the
// running executable at startup, or "" if it cannot be resolved or read.
func currentExecutableSHA256(execFn func() (string, error)) string {
	if execFn == nil {
		execFn = os.Executable
	}
	exe, err := execFn()
	if err != nil || exe == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
		exe = resolved
	}
	sum, err := selfupdate.FileSHA256(exe)
	if err != nil {
		return ""
	}
	return sum
}

// daemonBinaryStale reports whether a running daemon reporting runningHash on
// GET /v1/status must be restarted onto bin.
//
// An empty runningHash always forces a restart so pre-fix daemons that do not
// report binary_sha256 are upgraded onto bin. When runningHash is non-empty,
// bin is hashed on disk; if bin cannot be read, we conservatively keep the
// running daemon rather than restarting into an unreadable path.
func daemonBinaryStale(runningHash, bin string) bool {
	runningHash = strings.TrimSpace(runningHash)
	if runningHash == "" {
		return true
	}
	diskHash, err := selfupdate.FileSHA256(bin)
	if err != nil {
		return false
	}
	return !strings.EqualFold(runningHash, diskHash)
}

// ensureDaemon ensures the single unified OS service (`tunn` / `sh.tunn.client`
// / `tunn-node`, or detached fallback) is installed and running on bin.
//
// If the daemon is already answering on daemon.sock AND its reported startup
// binary SHA-256 matches bin on disk, it returns alreadyRunning=true without
// restarting the process (except on Windows when --system is explicitly
// requested over an existing session task, or --session is explicitly
// requested over an existing system task, in which case it replaces the
// scheduled task).
//
// If the running daemon reports a different binary SHA-256 or an empty hash
// (legacy pre-fix daemon), ensureDaemon restarts/re-installs the daemon onto
// bin and returns alreadyRunning=false.
//
// If daemon.sock is not answering, ensureDaemon sets cfg.EnsureRunning = true
// so InstallDaemon starts a stopped daemon even when its persisted OS service
// unit is unchanged on disk (synchronously when no daemon holds daemon.pid, or
// via detached restart if a legacy daemon still holds daemon.pid).
func ensureDaemon(cfg node.Config, bin string) (res node.InstallResult, alreadyRunning bool, err error) {
	cleanupLegacyUpService(cfg.Log)
	dc := newDaemonClient(daemonSockPath())
	if raw, ok := dc.fetchStatus(); ok {
		if appDeps.effectiveGOOS() == "windows" {
			isSys := node.IsSystemTask(cfg.StateDir)
			if (cfg.Persist == node.PersistSystem && !isSys) || (cfg.Persist == node.PersistSession && isSys) {
				cfg.ForceRestart = true
				res, err = appDeps.InstallDaemon(cfg, bin)
				return res, false, err
			}
		}
		var rep statusReport
		_ = json.Unmarshal(raw, &rep)
		if daemonBinaryStale(rep.BinarySHA256, bin) {
			if cfg.Log != nil {
				if strings.TrimSpace(rep.BinarySHA256) == "" {
					fmt.Fprintln(cfg.Log, "tunn.sh: running daemon predates binary version tracking; restarting daemon")
				} else {
					fmt.Fprintln(cfg.Log, "tunn.sh: on-disk binary changed; restarting daemon")
				}
			}
			st := node.Status(cfg)
			if (st.Mode == "detached" || st.Mode == "none") && (st.PID == 0 || st.PID == os.Getpid()) {
				dc.shutdownAndWait(context.Background())
			}
			cfg.ForceRestart = true
			res, err = appDeps.InstallDaemon(cfg, bin)
			return res, false, err
		}
		st := node.Status(cfg)
		return node.InstallResult{
			Path:     st.UnitPath,
			Fallback: st.Mode == "detached",
			System:   node.IsSystemTask(cfg.StateDir),
		}, true, nil
	}
	cfg.EnsureRunning = true
	res, err = appDeps.InstallDaemon(cfg, bin)
	return res, false, err
}

func waitDaemonSockReady(dc *daemonClient, bin string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		ready := false
		if bin != "" {
			ready = dc.matchesBinary(bin)
		} else {
			ready = dc.probe()
		}
		if ready {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("daemon control socket %s did not become ready", dc.sockPath)
		}
		time.Sleep(upReadyPoll)
	}
}

// daemonReadyOpts configures ensureDaemonReady for CLI start verbs
// (`tunn connect`, `tunn up`, `tunn expose`).
type daemonReadyOpts struct {
	// PreparePrefs, when non-nil, runs before ensureDaemon with matched=true if
	// a running daemon already answers on daemon.sock with a matching binary
	// SHA-256, or matched=false when the daemon is stopped or binary-stale.
	PreparePrefs func(matched bool) error

	// Config builds the node.Config passed to ensureDaemon (invoked after
	// PreparePrefs so updated prefs are reflected).
	Config func() node.Config

	// WaitSock, when true and ensureDaemon started or restarted the daemon,
	// waits for daemon.sock to answer with the current binary.
	WaitSock bool

	// WaitReady, when non-nil and ensureDaemon started or restarted the daemon,
	// runs a custom readiness wait instead of WaitSock (e.g. TCP panel ready).
	WaitReady func(res node.InstallResult) error
}

type daemonReadyResult struct {
	Client         *daemonClient
	Config         node.Config
	Install        node.InstallResult
	AlreadyRunning bool
}

// ensureDaemonReady uniformly checks binary staleness, invokes any caller
// prefs preparation hook, installs/restarts the unified daemon via
// ensureDaemon when stopped or binary-stale, and optionally waits for
// readiness.
func ensureDaemonReady(opts daemonReadyOpts) (daemonReadyResult, error) {
	dc := newDaemonClient(daemonSockPath())
	bin := resolveDaemonBinary(env.CacheDir(), appDeps.effectiveGOOS())
	if opts.PreparePrefs != nil {
		if err := opts.PreparePrefs(dc.matchesBinary(bin)); err != nil {
			return daemonReadyResult{}, err
		}
	}
	cfg := opts.Config()
	res, alreadyRunning, err := ensureDaemon(cfg, bin)
	if err != nil {
		return daemonReadyResult{}, err
	}
	if !alreadyRunning {
		if opts.WaitReady != nil {
			if err := opts.WaitReady(res); err != nil {
				return daemonReadyResult{}, err
			}
		} else if opts.WaitSock {
			if err := waitDaemonSockReady(dc, bin, upReadyTimeout); err != nil {
				return daemonReadyResult{}, err
			}
		}
	}
	return daemonReadyResult{
		Client:         dc,
		Config:         cfg,
		Install:        res,
		AlreadyRunning: alreadyRunning,
	}, nil
}

// daemonStopOpts configures stopDaemonSubsystem for CLI stop verbs
// (`tunn disconnect`, `tunn down`, `tunn expose rm`).
type daemonStopOpts struct {
	StopOnline          func(ctx context.Context, dc *daemonClient) (subsystemSummary, error)
	StopOffline         func() (subsystemSummary, error)
	AfterStop           func(daemonLive bool)
	DisconnectErrPrefix string
}

type daemonStopResult struct {
	DaemonLive bool
	Summary    subsystemSummary
	KeptAlive  bool
	Actions    []string
}

// stopDaemonSubsystem unifies the probe -> stop (or offline prefs fallback) ->
// remaining-subsystem check -> shutdownAndWait + node.Disconnect flow shared
// across `tunn disconnect`, `tunn down`, and `tunn expose rm`.
func stopDaemonSubsystem(ctx context.Context, opts daemonStopOpts) (daemonStopResult, error) {
	dc := newDaemonClient(daemonSockPath())
	var (
		daemonLive bool
		summary    subsystemSummary
		err        error
	)
	if dc.probe() {
		daemonLive = true
		summary, err = opts.StopOnline(ctx, dc)
	} else {
		summary, err = opts.StopOffline()
	}
	if err != nil {
		return daemonStopResult{}, err
	}
	if opts.AfterStop != nil {
		opts.AfterStop(daemonLive)
	}
	if summary.AnyActive {
		return daemonStopResult{
			DaemonLive: daemonLive,
			Summary:    summary,
			KeptAlive:  true,
		}, nil
	}
	if daemonLive {
		dc.shutdownAndWait(ctx)
	}
	actions, err := appDeps.effectiveDisconnectNode()(statusConfig())
	if err != nil {
		if opts.DisconnectErrPrefix != "" {
			return daemonStopResult{}, fmt.Errorf("%s: %w", opts.DisconnectErrPrefix, err)
		}
		return daemonStopResult{}, err
	}
	return daemonStopResult{
		DaemonLive: daemonLive,
		Summary:    summary,
		Actions:    actions,
	}, nil
}

func joinHumanList(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	default:
		return strings.Join(items[:len(items)-1], ", ") + ", and " + items[len(items)-1]
	}
}

// formatRemainingSubsystems formats the user-facing notice explaining which
// subsystems kept the unified daemon running and how to stop them.
func formatRemainingSubsystems(s subsystemSummary) string {
	var names, cmds []string
	if s.NodeRunning {
		names = append(names, "node")
		cmds = append(cmds, "`tunn disconnect`")
	}
	if s.DeviceRunning {
		names = append(names, "device")
		cmds = append(cmds, "`tunn down`")
	}
	if s.RemainingExpose > 0 {
		names = append(names, "expose")
		cmds = append(cmds, "`tunn expose rm --all`")
	}
	if len(names) == 0 {
		return ""
	}
	pronoun := names[0]
	if len(names) > 1 {
		pronoun = "them"
	}
	return fmt.Sprintf("daemon kept running for %s; run %s to stop %s too",
		joinHumanList(names), joinHumanList(cmds), pronoun)
}
