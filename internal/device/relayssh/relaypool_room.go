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

func preparePooledCfg(cfg RelayClientConfig) (RelayClientConfig, string, bool, error) {
	if cfg.Pool == nil {
		cfg.Pool = DefaultRelayPool()
	}
	if cfg.Signer == nil {
		return cfg, "", false, errors.New("relay: no caller key")
	}
	if hasUnkeyedHostKey(cfg) {
		return cfg, "", true, nil
	}
	return cfg, relayPoolKey(cfg), false, nil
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

func relayExecWithHostKey(ctx context.Context, cfg RelayClientConfig, cmd string) ([]byte, string, error) {
	cfg, key, unkeyed, err := preparePooledCfg(cfg)
	if err != nil {
		return nil, "", err
	}
	run := func() (rc *relayConn, out []byte, hostKey string, err error) {
		if unkeyed {
			rc, err = cfg.Pool.dialUnpooled(ctx, cfg)
		} else {
			rc, err = cfg.Pool.get(ctx, cfg, key)
		}
		if err != nil {
			return nil, nil, "", err
		}
		if unkeyed {
			defer rc.close()
		}
		rc.acquire()
		defer rc.release()

		sess, err := openPooledSession(ctx, cfg.Pool, rc)
		if err != nil {
			return rc, nil, "", err
		}

		stdout, err := sess.StdoutPipe()
		if err != nil {
			_ = sess.Close()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return rc, nil, "", ctxErr
			}
			return rc, nil, "", err
		}
		errb := &syncBuffer{}
		sess.Stderr = errb
		if err := startPooledSession(ctx, cfg.Pool, rc, sess, cmd); err != nil {
			if ctx.Err() != nil {
				go func() { _ = sess.Close() }()
			} else {
				_ = sess.Close()
			}
			return rc, nil, "", err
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
		if cfg.Pool.onExecStdout != nil {
			stdoutR = notifyReader{r: stdout, onRead: cfg.Pool.onExecStdout}
		}
		go func() {
			out, readErr := io.ReadAll(stdoutR)
			waitErr := sess.Wait()
			done <- execOutcome{out: out, readErr: readErr, waitErr: waitErr}
		}()

		var res execOutcome
		select {
		case res = <-done:
			_ = sess.Close()
		case <-ctx.Done():
			go func() { _ = sess.Close() }()
			return rc, nil, "", ctx.Err()
		}

		if ctxErr := ctx.Err(); ctxErr != nil {
			return rc, nil, "", ctxErr
		}
		if res.readErr != nil {
			return rc, nil, "", execSessionErr(errb, res.readErr)
		}
		if res.waitErr != nil {
			// A reason on stderr is the relay's own answer (e.g. an unknown
			// room): surface it rather than the bare exit error.
			return rc, nil, "", execSessionErr(errb, res.waitErr)
		}
		return rc, res.out, rc.hostKey, nil
	}
	rc, out, hostKey, err := run()
	if err != nil && ctx.Err() == nil && relayConnDead(err) {
		if errors.Is(err, context.DeadlineExceeded) {
			cfg.Pool.retire(rc)
		} else {
			cfg.Pool.drop(rc)
		}
		rc, out, hostKey, err = run()
		if err != nil && ctx.Err() == nil && relayConnDead(err) {
			if errors.Is(err, context.DeadlineExceeded) {
				cfg.Pool.retire(rc)
			} else {
				cfg.Pool.drop(rc)
			}
		}
	}
	return out, hostKey, wrapRelayRefusal(err)
}

// roomWatchMaxLine bounds a single `info --json --watch` snapshot line.
const roomWatchMaxLine = 4 * 1024 * 1024

// openPooledSession runs rc.client.NewSession under pool.effectiveWatchSetupTimeout()
// without touching the shared pooled connection on a caller cancel (matching
// RelayClient's setup invariant). If ctx ends while NewSession is in flight, it
// returns ctx.Err() immediately and closes the session if it arrives later;
// only a connection-level failure or the setup timeout expiring with a live ctx
// retires rc via pool.retire (idle connections close immediately; connections
// with activeRefs > 0 drain until their last pin releases).
func openPooledSession(ctx context.Context, pool *RelayPool, rc *relayConn) (*ssh.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sctx, cancel := context.WithTimeout(ctx, pool.effectiveWatchSetupTimeout())
	defer cancel()
	type outcome struct {
		sess *ssh.Session
		err  error
	}
	ch := make(chan outcome)
	abandoned := make(chan struct{})
	go func() {
		sess, err := rc.client.NewSession()
		select {
		case ch <- outcome{sess, err}:
		case <-abandoned:
			if sess != nil {
				_ = sess.Close()
			}
		}
	}()
	select {
	case o := <-ch:
		if err := ctx.Err(); err != nil {
			if o.sess != nil {
				_ = o.sess.Close()
			}
			return nil, err
		}
		if o.err != nil {
			if relayConnDead(o.err) {
				pool.retire(rc)
			}
			return nil, o.err
		}
		return o.sess, nil
	case <-sctx.Done():
		close(abandoned)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pool.retire(rc)
		return nil, sctx.Err()
	}
}

// startPooledSession runs sess.Start under pool.effectiveWatchSetupTimeout()
// with the same shared-connection invariant as openPooledSession: a caller
// cancel maps to ctx.Err() without touching rc, while a connection-level
// failure or the setup timeout expiring with a live ctx retires rc via
// pool.retire (idle connections close immediately; activeRefs > 0 drains).
func startPooledSession(ctx context.Context, pool *RelayPool, rc *relayConn, sess *ssh.Session, cmd string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sctx, cancel := context.WithTimeout(ctx, pool.effectiveWatchSetupTimeout())
	defer cancel()
	ch := make(chan error, 1)
	go func() {
		ch <- sess.Start(cmd)
	}()
	select {
	case err := <-ch:
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil && relayConnDead(err) {
			pool.retire(rc)
		}
		return err
	case <-sctx.Done():
		if err := ctx.Err(); err != nil {
			return err
		}
		pool.retire(rc)
		return sctx.Err()
	}
}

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
	cfg, key, unkeyed, err := preparePooledCfg(cfg)
	if err != nil {
		return err
	}
	run := func() (rc *relayConn, gotLine bool, err error) {
		if unkeyed {
			rc, err = cfg.Pool.dialUnpooled(ctx, cfg)
		} else {
			rc, err = cfg.Pool.get(ctx, cfg, key)
		}
		if err != nil {
			return nil, false, err
		}
		if unkeyed {
			defer rc.close()
		}
		rc.acquire()
		defer rc.release()

		sess, err := openPooledSession(ctx, cfg.Pool, rc)
		if err != nil {
			return rc, false, err
		}

		// Claim StdinPipe so x/crypto/ssh does not immediately send
		// SSH_MSG_CHANNEL_EOF when Start runs with a nil Stdin. A server that
		// holds the watch stream open until client EOF would otherwise close
		// the channel prematurely before ctx is cancelled.
		if _, err := sess.StdinPipe(); err != nil {
			go func() { _ = sess.Close() }()
			if ctx.Err() != nil {
				return rc, false, ctx.Err()
			}
			return rc, false, err
		}

		stdout, err := sess.StdoutPipe()
		if err != nil {
			go func() { _ = sess.Close() }()
			if ctx.Err() != nil {
				return rc, false, ctx.Err()
			}
			return rc, false, err
		}
		errb := &syncBuffer{}
		sess.Stderr = errb
		if err := startPooledSession(ctx, cfg.Pool, rc, sess, "info --json --watch"); err != nil {
			go func() { _ = sess.Close() }()
			return rc, false, err
		}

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
						go func() { _ = sess.Close() }()
						if err := ctx.Err(); err != nil {
							return rc, gotLine, err
						}
						if res.scanErr != nil {
							return rc, gotLine, res.scanErr
						}
						if res.waitErr != nil {
							return rc, gotLine, execSessionErr(errb, res.waitErr)
						}
						return rc, gotLine, io.ErrUnexpectedEOF
					case <-ctx.Done():
						go func() { _ = sess.Close() }()
						return rc, gotLine, ctx.Err()
					}
				}
				gotLine = true
				rc.touch()
				if onLine != nil {
					onLine(line, rc.hostKey)
				}
			case <-ctx.Done():
				go func() { _ = sess.Close() }()
				return rc, gotLine, ctx.Err()
			}
		}
	}
	rc, gotLine, err := run()
	if err != nil && !gotLine && ctx.Err() == nil && relayConnDead(err) {
		if errors.Is(err, context.DeadlineExceeded) {
			cfg.Pool.retire(rc)
		} else {
			cfg.Pool.drop(rc)
		}
		_, _, err = run()
	}
	return wrapRelayRefusal(err)
}
