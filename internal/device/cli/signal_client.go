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
	"tunn.sh/internal/x/link"
)

// Caller half of the persistent multiplexed signaling path (the proxy half
// lives in signal_proxy.go and signal_mux.go).
//
// Transport.Resolve / StartPunch / Relay use signalClient.request to dial
// $runtimeDir/signal-<identity-hash>.sock and, when no proxy is warm, spawn a
// detached `tunn _signal` under $runtimeDir/signal-<identity-hash>.lock, then
// issue one NDJSON SignalReq and read its SignalResp.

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

// signalClient configures the caller-side signaling path to the local
// `tunn _signal` proxy. Its zero value uses production defaults (runtimeDir(),
// signalSSHCmd(), $HOME/$SSH_AUTH_SOCK, launch, defaultSignalExec);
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
// spawns a fresh proxy and retries once; mid-stream failures return the error
// directly without re-issuing the request.
func (c signalClient) requestStream(ctx context.Context, relay, op, target string, payload any, onResp func(proto.SignalResp) bool) error {
	raw, err := signalPayload(payload)
	if err != nil {
		return err
	}
	sock := c.socketPath(relay)
	req := proto.SignalReq{ID: 1, Op: op, Target: target, Payload: raw}
	emitted, err := signalRoundTripStream(ctx, sock, req, onResp)
	if err == nil {
		return nil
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
	_, err = signalRoundTripStream(ctx, sock, req, onResp)
	return err
}

// signalRoundTrip dials the proxy socket and exchanges one request/response.
func signalRoundTrip(ctx context.Context, sock string, req proto.SignalReq) (proto.SignalResp, error) {
	var last proto.SignalResp
	_, err := signalRoundTripStream(ctx, sock, req, func(resp proto.SignalResp) bool {
		last = resp
		return true
	})
	if err != nil {
		return proto.SignalResp{}, err
	}
	return last, nil
}

// signalRoundTripStream dials the proxy socket, writes req, and reads
// SignalResp frames until a terminal frame (More == false) arrives, onResp
// returns false, or the connection fails / ctx is canceled. It returns whether
// at least one frame was delivered to onResp.
func signalRoundTripStream(ctx context.Context, sock string, req proto.SignalReq, onResp func(proto.SignalResp) bool) (bool, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", sock)
	if err != nil {
		return false, err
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
			return false, ctx.Err()
		}
		return false, err
	}
	br := bufio.NewReader(conn)
	emitted := false
	for {
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(br, &resp); err != nil {
			if ctx.Err() != nil {
				return emitted, ctx.Err()
			}
			return emitted, err
		}
		if resp.Error == proto.SignalUnavailable {
			return emitted, errors.New(proto.SignalUnavailable)
		}
		emitted = true
		keepGoing := true
		if onResp != nil {
			keepGoing = onResp(resp)
		}
		if !resp.More || !keepGoing {
			return emitted, nil
		}
	}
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
