package sshresolve

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/crypto/ssh"
)

// RelayDialFunc matches DialRelaySSH so callers and tests can inject a custom
// relay dialer into RunRelayCommandWithDial and OpenRelayCommandStreamWithDial.
type RelayDialFunc func(ctx context.Context, opts RelayDialOptions) (*ssh.Client, bool, error)

// RelayCommandError is returned when a remote relay command exits with an error
// after writing diagnostic text to stderr.
type RelayCommandError struct {
	Stderr string
	Err    error
}

func (e *RelayCommandError) Error() string {
	if msg := strings.TrimSpace(e.Stderr); msg != "" {
		return fmt.Sprintf("%v: %s", e.Err, msg)
	}
	return e.Err.Error()
}

func (e *RelayCommandError) Unwrap() error { return e.Err }

// RunRelayCommand dials the relay via DialRelaySSH, runs command in a single
// SSH session bounded by ctx, and returns its stdout bytes. When the remote
// command exits non-zero after writing to stderr, the returned error wraps
// *RelayCommandError so callers can inspect the captured stderr.
func RunRelayCommand(ctx context.Context, opts RelayDialOptions, command string) ([]byte, error) {
	return RunRelayCommandWithDial(ctx, opts, command, nil, nil)
}

// RunRelayCommandWithDial is like RunRelayCommand with an optional dialFn test
// seam (nil uses DialRelaySSH) and an optional stderrSink that receives live
// remote stderr bytes while also capturing stderr for error reporting.
func RunRelayCommandWithDial(
	ctx context.Context,
	opts RelayDialOptions,
	command string,
	dialFn RelayDialFunc,
	stderrSink io.Writer,
) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if dialFn == nil {
		dialFn = DialRelaySSH
	}
	client, _, err := dialFn(ctx, opts)
	if err != nil {
		return nil, err
	}
	var sess *ssh.Session
	defer func() {
		// Close client before sess so a blackholed socket never blocks
		// sess.Close waiting on x/crypto/ssh's handshakeTransport.mu.
		_ = client.Close()
		if sess != nil {
			_ = sess.Close()
		}
	}()

	stop := context.AfterFunc(ctx, func() {
		_ = client.Close()
	})
	defer stop()

	sess, err = client.NewSession()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	sess.Stdout = &stdoutBuf
	if stderrSink != nil {
		sess.Stderr = io.MultiWriter(stderrSink, &stderrBuf)
	} else {
		sess.Stderr = &stderrBuf
	}
	if err := sess.Run(command); err != nil {
		if msg := strings.TrimSpace(stderrBuf.String()); msg != "" {
			return nil, &RelayCommandError{Stderr: msg, Err: err}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return stdoutBuf.Bytes(), nil
}

// OpenRelayCommandStream dials the relay via DialRelaySSH, starts command, and
// returns its stdout as an io.ReadCloser whose Close waits for sess.Wait so
// remote errors or truncations surface cleanly on Close.
func OpenRelayCommandStream(ctx context.Context, opts RelayDialOptions, command string) (io.ReadCloser, error) {
	return OpenRelayCommandStreamWithDial(ctx, opts, command, nil)
}

// OpenRelayCommandStreamWithDial is like OpenRelayCommandStream with an
// optional dialFn test seam (nil uses DialRelaySSH).
func OpenRelayCommandStreamWithDial(
	ctx context.Context,
	opts RelayDialOptions,
	command string,
	dialFn RelayDialFunc,
) (io.ReadCloser, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if dialFn == nil {
		dialFn = DialRelaySSH
	}
	client, _, err := dialFn(ctx, opts)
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
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	var stderr bytes.Buffer
	sess.Stderr = &stderr
	stdout, err := sess.StdoutPipe()
	if err != nil {
		stop()
		_ = client.Close()
		_ = sess.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if err := sess.Start(command); err != nil {
		stop()
		_ = client.Close()
		_ = sess.Close()
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, &RelayCommandError{Stderr: msg, Err: err}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return &relayCommandStream{
		ctx:    ctx,
		r:      stdout,
		client: client,
		sess:   sess,
		stderr: &stderr,
		stop:   stop,
	}, nil
}

type relayCommandStream struct {
	ctx    context.Context
	r      io.Reader
	client *ssh.Client
	sess   *ssh.Session
	stderr *bytes.Buffer
	stop   func() bool
	eof    atomic.Bool
	once   sync.Once
	err    error
}

func (s *relayCommandStream) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if errors.Is(err, io.EOF) {
		s.eof.Store(true)
	}
	return n, err
}

func (s *relayCommandStream) Close() error {
	s.once.Do(func() {
		hitEOF := s.eof.Load()
		if !hitEOF {
			// Close client before sess so a blackholed socket (e.g. a concurrent
			// Read window-adjust holding x/crypto/ssh's handshakeTransport.mu)
			// tears down the underlying net.Conn instead of deadlocking in sess.Close.
			_ = s.client.Close()
			_ = s.sess.Close()
		}
		waitErr := s.sess.Wait()
		_ = s.client.Close()
		_ = s.sess.Close()
		s.stop()
		if waitErr != nil && hitEOF {
			if msg := strings.TrimSpace(s.stderr.String()); msg != "" {
				s.err = &RelayCommandError{Stderr: msg, Err: waitErr}
			} else if s.ctx.Err() != nil {
				s.err = s.ctx.Err()
			} else {
				s.err = waitErr
			}
		}
	})
	return s.err
}
