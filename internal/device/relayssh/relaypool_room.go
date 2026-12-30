package relayssh

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"strings"

	"golang.org/x/crypto/ssh"
)

// ── room info over the shared relay pool ────────────────────────────────────

// RoomInfo runs `info --json` on the pooled relay connection for cfg and
// returns the relay's raw JSON output. It warms the shared pool on the first
// call, so a later dial / terminal open — and the next room refresh — reuses the
// same warm relay *ssh.Client instead of paying a fresh TCP + SSH handshake.
// A connection-level failure drops the cached connection and retries once.
func RoomInfo(ctx context.Context, cfg RelayClientConfig) ([]byte, error) {
	out, _, err := RoomInfoWithHostKey(ctx, cfg)
	return out, err
}

// RoomInfoWithHostKey runs `info --json` on the pooled relay connection for cfg
// and returns both the relay's raw JSON output and the server's observed (or
// verified) host key in OpenSSH authorized_keys form.
func RoomInfoWithHostKey(ctx context.Context, cfg RelayClientConfig) ([]byte, string, error) {
	return relayExecWithHostKey(ctx, cfg, "info --json")
}

// RelayExec runs a single command (e.g. `push register ...` or
// `push unregister`) on the pooled relay connection for cfg and returns its
// stdout. It reuses DefaultRelayPool() when cfg.Pool is nil and retries once on
// a connection-level failure, matching RoomInfoWithHostKey.
func RelayExec(ctx context.Context, cfg RelayClientConfig, cmd string) ([]byte, error) {
	if strings.TrimSpace(cmd) == "" {
		return nil, errors.New("relay: empty command")
	}
	out, _, err := relayExecWithHostKey(ctx, cfg, cmd)
	return out, err
}

func acquirePooledSession(ctx context.Context, cfg RelayClientConfig) (*RelayPool, *relayConn, *ssh.Session, func(), error) {
	if cfg.Pool == nil {
		cfg.Pool = DefaultRelayPool()
	}
	if cfg.Signer == nil {
		return nil, nil, nil, nil, errors.New("relay: no caller key")
	}
	var rc *relayConn
	var err error
	unkeyed := hasUnkeyedHostKey(cfg)
	if unkeyed {
		rc, err = cfg.Pool.dialUnpooled(ctx, cfg)
	} else {
		rc, err = cfg.Pool.get(ctx, cfg, relayPoolKey(cfg))
	}
	if err != nil {
		return cfg.Pool, nil, nil, nil, err
	}
	rc.acquire()
	release := func() {
		rc.release()
		if unkeyed {
			rc.close()
		}
	}
	sess, err := pooledWatchSetup(ctx, cfg.Pool, rc, rc.client.NewSession)
	if err != nil {
		release()
		return cfg.Pool, rc, nil, nil, err
	}
	return cfg.Pool, rc, sess, release, nil
}

func retireOrDropRoomConn(ctx context.Context, pool *RelayPool, rc *relayConn, err error) bool {
	if err == nil || ctx.Err() != nil || !relayConnDead(err) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		pool.retire(rc)
	} else {
		pool.drop(rc)
	}
	return true
}

func execSessionErr(errb *syncBuffer, err error) error {
	if msg := strings.TrimSpace(errb.String()); msg != "" {
		return errors.New(msg)
	}
	return err
}

type notifyReader struct {
	r      io.Reader
	onRead func(int)
}

func (n notifyReader) Read(p []byte) (int, error) {
	k, err := n.r.Read(p)
	if k > 0 && n.onRead != nil {
		n.onRead(k)
	}
	return k, err
}

// pooledWatchSetup runs one connection-touching setup step (NewSession or
// Start) under pool.effectiveWatchSetupTimeout() without touching the shared
// pooled connection on a caller cancel (matching RelayClient's setup
// invariant). If ctx ends while fn is in flight, it returns ctx.Err()
// immediately and closes any late-arriving io.Closer; only a connection-level
// failure or the setup timeout expiring with a live ctx retires rc via
// pool.retire (idle connections close immediately; connections with
// activeRefs > 0 drain until their last pin releases).
func pooledWatchSetup[T any](ctx context.Context, pool *RelayPool, rc *relayConn, fn func() (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	sctx, cancel := context.WithTimeout(ctx, pool.effectiveWatchSetupTimeout())
	defer cancel()
	type outcome struct {
		v   T
		err error
	}
	ch := make(chan outcome)
	go func() {
		v, err := fn()
		select {
		case ch <- outcome{v, err}:
		case <-sctx.Done():
			closeIfCloser(v)
		}
	}()
	select {
	case o := <-ch:
		if err := ctx.Err(); err != nil {
			go closeIfCloser(o.v)
			return zero, err
		}
		if o.err != nil {
			if relayConnDead(o.err) {
				pool.retire(rc)
			}
			return zero, o.err
		}
		return o.v, nil
	case <-sctx.Done():
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		pool.retire(rc)
		return zero, sctx.Err()
	}
}

func startPooledCmd(ctx context.Context, pool *RelayPool, rc *relayConn, sess *ssh.Session, cmd string) (io.Reader, *syncBuffer, error) {
	stdout, err := sess.StdoutPipe()
	if err != nil {
		go func() { _ = sess.Close() }()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, nil, ctxErr
		}
		return nil, nil, err
	}
	errb := &syncBuffer{}
	sess.Stderr = errb
	if _, err := pooledWatchSetup(ctx, pool, rc, func() (struct{}, error) {
		return struct{}{}, sess.Start(cmd)
	}); err != nil {
		go func() { _ = sess.Close() }()
		return nil, nil, err
	}
	return stdout, errb, nil
}

func relayExecWithHostKey(ctx context.Context, cfg RelayClientConfig, cmd string) ([]byte, string, error) {
	run := func() (pool *RelayPool, rc *relayConn, out []byte, hostKey string, err error) {
		pool, rc, sess, release, err := acquirePooledSession(ctx, cfg)
		if err != nil {
			return pool, rc, nil, "", err
		}
		defer release()

		stdout, errb, err := startPooledCmd(ctx, pool, rc, sess, cmd)
		if err != nil {
			return pool, rc, nil, "", err
		}

		// Read stdout and wait off the caller goroutine so cancelling ctx over a
		// half-open socket returns immediately and drops rc.release() instead
		// of stalling on SSH_MSG_CHANNEL_CLOSE / ch.pending.
		type execOutcome struct {
			out     []byte
			readErr error
			waitErr error
		}
		done := make(chan execOutcome, 1)
		stdoutR := stdout
		if pool.onExecStdout != nil {
			stdoutR = notifyReader{r: stdout, onRead: pool.onExecStdout}
		}
		go func() {
			out, readErr := io.ReadAll(stdoutR)
			waitErr := sess.Wait()
			done <- execOutcome{out: out, readErr: readErr, waitErr: waitErr}
		}()

		select {
		case res := <-done:
			go func() { _ = sess.Close() }()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return pool, rc, nil, "", ctxErr
			}
			if res.readErr != nil {
				return pool, rc, nil, "", execSessionErr(errb, res.readErr)
			}
			if res.waitErr != nil {
				// A reason on stderr is the relay's own answer (e.g. an unknown
				// room): surface it rather than the bare exit error.
				return pool, rc, nil, "", execSessionErr(errb, res.waitErr)
			}
			return pool, rc, res.out, rc.hostKey, nil
		case <-ctx.Done():
			go func() { _ = sess.Close() }()
			return pool, rc, nil, "", ctx.Err()
		}
	}
	pool, rc, out, hostKey, err := run()
	if retireOrDropRoomConn(ctx, pool, rc, err) {
		pool, rc, out, hostKey, err = run()
		retireOrDropRoomConn(ctx, pool, rc, err)
	}
	return out, hostKey, wrapRelayRefusal(err)
}

// roomWatchMaxLine bounds a single `info --json --watch` snapshot line.
const roomWatchMaxLine = 4 * 1024 * 1024

// RoomWatch opens `info --json --watch` on the pooled relay connection for cfg
// and delivers each newline-delimited JSON snapshot line to onLine until ctx is
// cancelled or the stream ends. It reuses DefaultRelayPool() when cfg.Pool is
// nil, and retries once if the pooled connection was already dead before any
// line arrived.
func RoomWatch(ctx context.Context, cfg RelayClientConfig, onLine func(line []byte)) error {
	return RoomWatchWithHostKey(ctx, cfg, func(line []byte, _ string) {
		if onLine != nil {
			onLine(line)
		}
	})
}

// RoomWatchWithHostKey opens `info --json --watch` on the pooled relay
// connection for cfg and delivers each newline-delimited JSON snapshot line
// along with the relay server's observed (or verified) SSH host key in OpenSSH
// authorized_keys form.
func RoomWatchWithHostKey(ctx context.Context, cfg RelayClientConfig, onLine func(line []byte, hostKey string)) error {
	run := func() (pool *RelayPool, rc *relayConn, gotLine bool, err error) {
		pool, rc, sess, release, err := acquirePooledSession(ctx, cfg)
		if err != nil {
			return pool, rc, false, err
		}
		defer release()

		// Claim StdinPipe so x/crypto/ssh does not immediately send
		// SSH_MSG_CHANNEL_EOF when Start runs with a nil Stdin. A server that
		// holds the watch stream open until client EOF would otherwise close
		// the channel prematurely before ctx is cancelled.
		if _, err := sess.StdinPipe(); err != nil {
			go func() { _ = sess.Close() }()
			if ctx.Err() != nil {
				return pool, rc, false, ctx.Err()
			}
			return pool, rc, false, err
		}

		stdout, errb, err := startPooledCmd(ctx, pool, rc, sess, "info --json --watch")
		if err != nil {
			return pool, rc, false, err
		}
		defer func() { go func() { _ = sess.Close() }() }()

		// Scan stdout and wait off the caller goroutine so cancelling ctx over a
		// half-open socket returns immediately and drops rc.release() instead
		// of stalling on SSH_MSG_CHANNEL_CLOSE / blocked reads.
		type watchOutcome struct {
			scanErr error
			waitErr error
		}
		lines := make(chan []byte, 16)
		done := make(chan watchOutcome, 1)
		go func() {
			sc := bufio.NewScanner(stdout)
			sc.Buffer(make([]byte, 0, 64*1024), roomWatchMaxLine)
			for sc.Scan() {
				line := bytes.TrimSpace(sc.Bytes())
				if len(line) == 0 {
					continue
				}
				cp := make([]byte, len(line))
				copy(cp, line)
				select {
				case lines <- cp:
				case <-ctx.Done():
					return
				}
			}
			scanErr := sc.Err()
			close(lines)
			var waitErr error
			if ctx.Err() == nil {
				waitErr = sess.Wait()
			}
			done <- watchOutcome{scanErr: scanErr, waitErr: waitErr}
		}()

		for {
			select {
			case line, ok := <-lines:
				if !ok {
					select {
					case res := <-done:
						if err := ctx.Err(); err != nil {
							return pool, rc, gotLine, err
						}
						if res.scanErr != nil {
							return pool, rc, gotLine, res.scanErr
						}
						if res.waitErr != nil {
							return pool, rc, gotLine, execSessionErr(errb, res.waitErr)
						}
						return pool, rc, gotLine, io.ErrUnexpectedEOF
					case <-ctx.Done():
						return pool, rc, gotLine, ctx.Err()
					}
				}
				gotLine = true
				rc.touch()
				if onLine != nil {
					onLine(line, rc.hostKey)
				}
			case <-ctx.Done():
				return pool, rc, gotLine, ctx.Err()
			}
		}
	}
	pool, rc, gotLine, err := run()
	if !gotLine && retireOrDropRoomConn(ctx, pool, rc, err) {
		_, _, _, err = run()
	}
	return wrapRelayRefusal(err)
}
