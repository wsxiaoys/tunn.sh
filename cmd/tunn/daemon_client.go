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
	return c.postTimeout(ctx, path, reqBody, respOut, 15*time.Second)
}

func (c *daemonClient) postTimeout(ctx context.Context, path string, reqBody any, respOut any, timeout time.Duration) error {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://daemon"+path, bodyReader)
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
			return errors.New(errObj.Error)
		}
		msg := strings.TrimSpace(string(raw))
		if msg == "" {
			msg = resp.Status
		}
		return fmt.Errorf("%s: %s", path, msg)
	}
	if respOut != nil && len(raw) > 0 {
		return json.Unmarshal(raw, respOut)
	}
	return nil
}

func (c *daemonClient) nodeStart(ctx context.Context) error {
	return c.post(ctx, "/v1/node/start", nil, nil)
}

func (c *daemonClient) nodeStop(ctx context.Context) error {
	return c.post(ctx, "/v1/node/stop", nil, nil)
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
}

func (c *daemonClient) deviceStop(ctx context.Context) (deviceStopResp, error) {
	var out deviceStopResp
	err := c.post(ctx, "/v1/device/stop", nil, &out)
	return out, err
}

func (c *daemonClient) exposeList(ctx context.Context) (exposeListResp, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://daemon/v1/expose", nil)
	if err != nil {
		return exposeListResp{}, err
	}
	client := c.httpClient(10 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return exposeListResp{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return exposeListResp{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errObj struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &errObj) == nil && errObj.Error != "" {
			return exposeListResp{}, errors.New(errObj.Error)
		}
		return exposeListResp{}, fmt.Errorf("/v1/expose: %s", resp.Status)
	}
	var out exposeListResp
	if err := json.Unmarshal(raw, &out); err != nil {
		return exposeListResp{}, err
	}
	return out, nil
}

func (c *daemonClient) exposeAdd(ctx context.Context, req exposeAddReq) (exposeStatus, error) {
	var out exposeStatus
	err := c.postTimeout(ctx, "/v1/expose/add", req, &out, 20*time.Second)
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
	if exe, err := appDeps.Executable(); err == nil && exe != "" {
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
func ensureDaemon(cfg node.Config, bin string) (res node.InstallResult, alreadyRunning bool, err error) {
	cleanupLegacyUpService(cfg.Log)
	dc := newDaemonClient(daemonSockPath())
	if raw, ok := dc.fetchStatus(); ok {
		if appDeps.GOOS == "windows" {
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
	res, err = appDeps.InstallDaemon(cfg, bin)
	return res, false, err
}
