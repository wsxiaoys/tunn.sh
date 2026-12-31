package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/flock"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/x/link"
)

// Caller half of the persistent multiplexed signaling path (the proxy half
// lives in signal_proxy.go and signal_mux.go).
//
// Transport.Resolve / StartPunch / Relay use signalClient.request to dial
// $runtimeDir/s-<12hex> and, when no proxy is warm, spawn a detached
// `tunn _signal` under $runtimeDir/s-<12hex>.l, then issue one NDJSON
// SignalReq and read its SignalResp.

const (
	// signalSpawnWait bounds how long a caller waits for a freshly spawned
	// proxy's socket to become dialable.
	signalSpawnWait = 3 * time.Second
	// signalRequestTimeout bounds one request against the proxy when the caller
	// context carries no tighter deadline. Derived from link.PunchTimeout so
	// signal ops cover a server-side cold wake without aborting mid-wake.
	signalRequestTimeout = link.PunchTimeout
	// signalOpRetire is a local-only op handled by the `tunn _signal` proxy
	// (never forwarded to the relay). It asks the proxy to tear down if it was
	// started at or before the cutoff carried in signalRetireReq.
	signalOpRetire = "retire"
	// signalRetireTimeout bounds the best-effort local Unix socket IPC for
	// signalClient.retire so RetireStalePool never stalls.
	signalRetireTimeout = 250 * time.Millisecond
	// signalCancelWriteTimeout bounds the best-effort SignalOpCancel write on
	// the local Unix socket when a caller cancels or stops early.
	signalCancelWriteTimeout = 50 * time.Millisecond
)

// errSignalStalled marks a signal proxy or upstream stream that failed a
// SignalOpPing liveness probe.
var errSignalStalled = errors.New("signal: stream stalled")

// signalRetireReq is the JSON payload for the local-only signalOpRetire op.
type signalRetireReq struct {
	Before   time.Time `json:"before"`
	Shutdown bool      `json:"shutdown,omitempty"`
}

// signalRetireResp is the JSON payload returned by signalOpRetire.
type signalRetireResp struct {
	Retired    bool `json:"retired"`
	Persistent bool `json:"persistent,omitempty"`
}

// signalClient configures the caller-side signaling path to the local
// `tunn _signal` proxy. Its zero value uses production defaults (runtimeDir(),
// signalSSHCmd(), $HOME/$SSH_AUTH_SOCK, launch, defaultSignalExec);
// tests populate its fields to isolate parallel runs without touching package
// vars or process environment variables.
type signalClient struct {
	runtimeDir    string
	sshCmd        []string
	home          string
	hasHome       bool
	agentSock     string
	hasAgent      bool
	goos          string
	spawnFn       func(relay, sock string) error
	execFn        func() (string, error)
	pingThreshold time.Duration // 0 = defaultSignalPingThreshold; < 0 disables
	pingTimeout   time.Duration // 0 = defaultSignalPingTimeout
}

func (c signalClient) effectivePingThreshold() time.Duration {
	if c.pingThreshold < 0 {
		return 0
	}
	if c.pingThreshold > 0 {
		return c.pingThreshold
	}
	return defaultSignalPingThreshold
}

func (c signalClient) effectivePingTimeout() time.Duration {
	if c.pingTimeout > 0 {
		return c.pingTimeout
	}
	return defaultSignalPingTimeout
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

// request issues one single-response signaling op to the relay through the
// local signal proxy, spawning the proxy if none is warm. An op that ran
// returns a SignalResp whose OK reflects the application result.
func (c signalClient) request(ctx context.Context, relay, op, target string, payload any) (proto.SignalResp, error) {
	var last proto.SignalResp
	err := c.requestStream(ctx, relay, op, target, payload, func(resp proto.SignalResp) bool {
		last = resp
		return true
	})
	if err != nil {
		return proto.SignalResp{}, err
	}
	return last, nil
}

// requestStream issues one streaming signaling op through the local signal
// proxy, spawning the proxy if none is warm, and invokes onResp for each
// SignalResp frame until a terminal frame (More == false) arrives or onResp
// returns false. If the proxy failed before delivering any frame, requestStream
// retires a stalled proxy, spawns a fresh proxy if needed, and retries once;
// mid-stream failures retire a stalled proxy and return the error directly
// without re-issuing the request.
func (c signalClient) requestStream(ctx context.Context, relay, op, target string, payload any, onResp func(proto.SignalResp) bool) error {
	raw, err := signalPayload(payload)
	if err != nil {
		return err
	}
	sock := c.socketPath(relay)
	req := proto.SignalReq{ID: 1, Op: op, Target: target, Payload: raw}
	var denied bool
	wrapped := func(resp proto.SignalResp) bool {
		if !resp.OK && resp.Code == link.ErrCodeDenied {
			denied = true
		}
		if onResp != nil {
			return onResp(resp)
		}
		return true
	}
	before := time.Now()
	emitted, err := c.roundTripStream(ctx, sock, req, wrapped)
	if err == nil {
		if denied {
			// Defense-in-depth for pre-existing warm proxies (e.g. an older
			// proxy binary that does not self-retire on ErrCodeDenied): retire
			// only if it predates this attempt so a freshly rebuilt upstream is
			// never disturbed.
			c.retire(relay, before)
		}
		return nil
	}
	if errors.Is(err, errSignalStalled) {
		c.retire(relay, time.Time{})
	}
	if emitted {
		return err
	}
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if err := c.spawn(ctx, relay, sock); err != nil {
		return err
	}
	_, err = c.roundTripStream(ctx, sock, req, onResp)
	return err
}

// signalRoundTrip dials the proxy socket and exchanges one request/response.
func signalRoundTrip(ctx context.Context, sock string, req proto.SignalReq) (proto.SignalResp, error) {
	var last proto.SignalResp
	_, err := (signalClient{}).roundTripStream(ctx, sock, req, func(resp proto.SignalResp) bool {
		last = resp
		return true
	})
	if err != nil {
		return proto.SignalResp{}, err
	}
	return last, nil
}

// roundTripStream dials the proxy socket, writes req, and reads
// SignalResp frames until a terminal frame (More == false) arrives, onResp
// returns false, or the connection fails / ctx is canceled. It returns whether
// at least one frame was delivered to onResp.
func (c signalClient) roundTripStream(ctx context.Context, sock string, req proto.SignalReq, onResp func(proto.SignalResp) bool) (bool, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return false, err
	}
	done := make(chan struct{})
	defer func() {
		close(done)
		_ = conn.Close()
	}()

	deadline := time.Now().Add(signalRequestTimeout)
	if t, ok := ctx.Deadline(); ok && t.Before(deadline) {
		deadline = t
	}
	_ = conn.SetWriteDeadline(deadline)
	if err := proto.WriteSignalReq(conn, req); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, err
	}

	type readFrame struct {
		resp proto.SignalResp
		err  error
	}
	frames := make(chan readFrame, 1)
	go func() {
		br := bufio.NewReader(conn)
		for {
			var resp proto.SignalResp
			if err := proto.ReadSignalResp(br, &resp); err != nil {
				select {
				case frames <- readFrame{err: err}:
				case <-done:
				}
				return
			}
			select {
			case frames <- readFrame{resp: resp}:
			case <-done:
				return
			}
		}
	}()

	sendControl := func(ctrl proto.SignalReq, timeout time.Duration) error {
		_ = conn.SetWriteDeadline(time.Now().Add(timeout))
		return proto.WriteSignalReq(conn, ctrl)
	}

	opDur := time.Until(deadline)
	if opDur < 0 {
		opDur = 0
	}
	opTimer := time.NewTimer(opDur)
	defer opTimer.Stop()

	enablePing := req.Op != signalOpRetire && req.Op != proto.SignalOpPing && req.Op != proto.SignalOpCancel
	pingThresh := c.effectivePingThreshold()
	pingTimeout := c.effectivePingTimeout()

	var (
		silenceTimer *time.Timer
		silenceC     <-chan time.Time
		pingTimer    *time.Timer
		pingC        <-chan time.Time
		activePingID uint64
		nextPingID   = req.ID + 1
	)
	if enablePing && pingThresh > 0 {
		silenceTimer = time.NewTimer(pingThresh)
		silenceC = silenceTimer.C
		defer silenceTimer.Stop()
	}
	stopPingTimer := func() {
		if pingTimer != nil {
			pingTimer.Stop()
			pingTimer = nil
			pingC = nil
		}
		activePingID = 0
	}
	defer stopPingTimer()

	resetSilence := func() {
		if silenceTimer == nil {
			return
		}
		if !silenceTimer.Stop() {
			select {
			case <-silenceTimer.C:
			default:
			}
		}
		silenceTimer.Reset(pingThresh)
	}

	emitted := false
	for {
		select {
		case f := <-frames:
			if f.err != nil {
				if ctx.Err() != nil {
					return emitted, ctx.Err()
				}
				return emitted, f.err
			}
			resp := f.resp
			if activePingID != 0 && resp.ID == activePingID {
				stopPingTimer()
				if !resp.OK {
					return emitted, errSignalStalled
				}
				resetSilence()
				continue
			}
			if resp.ID != req.ID {
				continue
			}
			if resp.Error == proto.SignalUnavailable {
				return emitted, errors.New(proto.SignalUnavailable)
			}
			stopPingTimer()
			emitted = true
			keepGoing := true
			if onResp != nil {
				keepGoing = onResp(resp)
			}
			if !resp.More {
				return emitted, nil
			}
			if !keepGoing {
				_ = sendControl(proto.SignalReq{ID: req.ID, Op: proto.SignalOpCancel}, signalCancelWriteTimeout)
				return emitted, nil
			}
			resetSilence()

		case <-silenceC:
			if activePingID == 0 {
				activePingID = nextPingID
				nextPingID++
				if err := sendControl(proto.SignalReq{ID: activePingID, Op: proto.SignalOpPing}, pingTimeout); err != nil {
					return emitted, errSignalStalled
				}
				pingTimer = time.NewTimer(pingTimeout)
				pingC = pingTimer.C
			}

		case <-pingC:
			return emitted, errSignalStalled

		case <-opTimer.C:
			if enablePing {
				_ = sendControl(proto.SignalReq{ID: req.ID, Op: proto.SignalOpCancel}, signalCancelWriteTimeout)
			}
			if ctx.Err() != nil {
				return emitted, ctx.Err()
			}
			return emitted, errSignalStalled

		case <-ctx.Done():
			if enablePing {
				_ = sendControl(proto.SignalReq{ID: req.ID, Op: proto.SignalOpCancel}, signalCancelWriteTimeout)
			}
			return emitted, ctx.Err()
		}
	}
}

// retire asks an existing warm signal proxy for relay to tear down if it was
// started at or before before (or unconditionally when before is zero). It
// never spawns a replacement proxy and ignores all errors.
func (c signalClient) retire(relay string, before time.Time) {
	if relay == "" {
		return
	}
	sock := c.socketPath(relay)
	if !before.IsZero() {
		fi, err := os.Stat(sock)
		// Skip only when the socket strictly postdates before. Using After
		// (rather than !Before) matches Transport.RetireStalePool and avoids
		// silent no-ops when fi.ModTime() and before fall in the same coarse
		// wall-clock tick (e.g. Windows ~15.6ms GetSystemTimeAsFileTime / NTFS
		// ModTime). A rare same-tick retire of a freshly bound replacement
		// proxy is self-healing on the next dial.
		if err != nil || fi.ModTime().After(before) {
			return
		}
	}
	origID, err := statSocketIdentity(sock)
	if err != nil {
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
	// A persistent supervisor synchronously dropped its stale upstream before
	// replying while keeping its Unix socket bound, so the socket is already
	// ready for the next request without waiting for an inode change.
	if rresp.Persistent {
		return
	}
	// Wait until the retired standalone proxy has actually closed its listener
	// or been replaced by a fresh socket, so the next request cannot race back
	// onto the dying proxy.
	waitForSocketRetired(ctx, sock, origID)
}

func waitForSocketRetired(ctx context.Context, sock string, origID socketIdentity) {
	retired := func() bool {
		if origID.valid() {
			curID, err := statSocketIdentity(sock)
			if err != nil || !origID.same(curID) {
				return true
			}
		}
		return !signalDialable(sock)
	}
	if retired() {
		return
	}
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if retired() {
				return
			}
		}
	}
}

// WarmSignal ensures the detached signal proxy for relay is running, best
// effort, and returns. It is what `tunn _signal --warm` and the installers call
// so the very first resolve/punch after setup is warm.
func WarmSignal(ctx context.Context, relay string) error {
	return (signalClient{sshCmd: sshresolve.ResolveTargetSSH(ctx, signalSSHCmd(), "")}).warm(ctx, relay)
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

// spawn starts the detached `tunn _signal` proxy for relay if none is running.
// It serializes on the spawn lock, re-checks the socket under the lock (a
// concurrent spawner may have won), clears a stale socket file, and launches
// the child in its own session with stdio on /dev/null.
func (c signalClient) spawn(ctx context.Context, relay, sock string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := env.CheckUnixSocketPath(sock, "TUNN_RUNTIME"); err != nil {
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
	args := []string{"_signal", "--relay", relay, "--sock", sock}
	for _, tok := range c.sshCmd {
		args = append(args, "--ssh-arg", tok)
	}
	cmd := exec.Command(exe, args...)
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
