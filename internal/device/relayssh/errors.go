package relayssh

import (
	"bytes"
	"errors"
	"sync"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/x/link"
)

// ErrRelayRefused marks an error returned when the relay itself was reachable
// and explicitly refused to open a channel (e.g. target node offline).
var ErrRelayRefused = link.ErrRelayRefused

type relayRefusedError struct {
	err        error
	prohibited bool
}

func (e *relayRefusedError) Error() string      { return e.err.Error() }
func (e *relayRefusedError) Unwrap() error      { return e.err }
func (e *relayRefusedError) RelayRefused() bool { return true }
func (e *relayRefusedError) Fatal() bool        { return e.prohibited }
func (e *relayRefusedError) Is(target error) bool {
	return target == ErrRelayRefused
}

// RelayRefused reports whether err represents a relay-level channel refusal
// (wraps ErrRelayRefused, implements RelayRefused() bool returning true, or
// wraps an *ssh.OpenChannelError).
func RelayRefused(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrRelayRefused) {
		return true
	}
	var rr interface{ RelayRefused() bool }
	if errors.As(err, &rr) && rr.RelayRefused() {
		return true
	}
	var oce *ssh.OpenChannelError
	return errors.As(err, &oce)
}

// wrapRelayRefusal wraps err in relayRefusedError if it wraps an
// *ssh.OpenChannelError (and is not already wrapped), preserving its error
// message and errors.Is/errors.As chain.
func wrapRelayRefusal(err error) error {
	if err == nil {
		return nil
	}
	var existing *relayRefusedError
	if errors.As(err, &existing) {
		return err
	}
	var oce *ssh.OpenChannelError
	if errors.As(err, &oce) {
		return &relayRefusedError{
			err:        err,
			prohibited: oce.Reason == ssh.Prohibited,
		}
	}
	return err
}

// syncBuffer is an io.Writer over a bytes.Buffer guarded by a mutex. The
// x/crypto/ssh session stderr copier writes to it from a goroutine, so reading
// the captured diagnostics back while the session may still be live needs
// synchronization.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
