package ssh443

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync/atomic"
	"syscall"
	"time"
)

// classicTLSCurves is the single-packet curve preference list used when a
// first TLS handshake carrying Go's default hybrid post-quantum
// X25519MLKEM768 key share fails with a middlebox-like transport error before
// any server response arrives. Omitting ML-KEM keeps the ClientHello inside a
// single TCP segment (< 1,200 bytes).
var classicTLSCurves = []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384}

// tlsMLKEMProbeTimeout caps how long the initial (ML-KEM) TLS handshake may
// wait without receiving any bytes from the peer before triggering the classic
// single-packet fallback, provided the caller context still has remaining
// budget. It is a var so tests can shrink it deterministically.
var tlsMLKEMProbeTimeout = 4 * time.Second

const (
	probeStateWaiting uint32 = iota
	probeStateServer
	probeStateTimedOut
	probeStateDisarmed
)

// tlsReadObserver wraps the raw transport during the initial ML-KEM handshake
// attempt to record whether the peer sent any bytes before an error occurred,
// and to coordinate cleanly with the silent-stall probe timer.
type tlsReadObserver struct {
	net.Conn
	state atomic.Uint32
}

func (c *tlsReadObserver) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.state.Load() == probeStateWaiting {
		c.state.CompareAndSwap(probeStateWaiting, probeStateServer)
	}
	return n, err
}

// mlkemProbeBudget returns the probe duration for the first (ML-KEM) handshake
// attempt: min(tlsMLKEMProbeTimeout, remaining/2) when ctx carries a deadline,
// so a silently dropping middlebox cannot exhaust the caller's entire deadline
// before the classic-curve fallback gets a turn.
func mlkemProbeBudget(ctx context.Context) time.Duration {
	probe := tlsMLKEMProbeTimeout
	if probe <= 0 {
		return 0
	}
	dl, ok := ctx.Deadline()
	if !ok {
		return probe
	}
	remaining := time.Until(dl)
	if remaining <= 0 {
		return 0
	}
	if half := remaining / 2; half < probe {
		return half
	}
	return probe
}

// shouldFallbackToClassicTLS reports whether err from an initial ML-KEM TLS
// handshake looks like a middlebox resetting, closing, or silently stalling an
// oversized ClientHello before any server bytes arrived. Certificate
// verification errors, TLS alerts, non-TLS record headers, and caller-canceled
// contexts never trigger a fallback.
func shouldFallbackToClassicTLS(ctx context.Context, err error, probeState uint32) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if probeState == probeStateTimedOut {
		return true
	}
	if probeState == probeStateServer {
		return false
	}
	var certErr *tls.CertificateVerificationError
	if errors.As(err, &certErr) {
		return false
	}
	var alertErr tls.AlertError
	if errors.As(err, &alertErr) {
		return false
	}
	var recordHdrErr tls.RecordHeaderError
	if errors.As(err, &recordHdrErr) {
		return false
	}
	var (
		unknownAuth   x509.UnknownAuthorityError
		hostnameErr   x509.HostnameError
		certInvalid   x509.CertificateInvalidError
		constraintErr x509.ConstraintViolationError
		insecureAlg   x509.InsecureAlgorithmError
		sysRootsErr   x509.SystemRootsError
	)
	if errors.As(err, &unknownAuth) ||
		errors.As(err, &hostnameErr) ||
		errors.As(err, &certInvalid) ||
		errors.As(err, &constraintErr) ||
		errors.As(err, &insecureAlg) ||
		errors.As(err, &sysRootsErr) {
		return false
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNABORTED) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// dialTLSWithFallback dials a raw transport via dialRaw and completes a TLS
// handshake using cfg (preserving Go's default X25519MLKEM768 key exchange on
// attempt 1). If cfg leaves CurvePreferences unset (and allows TLS 1.3) and
// the first handshake fails with a middlebox-like transport error before any
// server bytes arrive, it dials a fresh transport via dialRaw and retries once
// with classicTLSCurves so the ClientHello fits in one TCP segment.
//
// cfg is never mutated.
func dialTLSWithFallback(
	ctx context.Context,
	dialRaw func(context.Context) (net.Conn, error),
	cfg *tls.Config,
	errPrefix string,
) (*tls.Conn, error) {
	raw, err := dialRaw(ctx)
	if err != nil {
		return nil, err
	}

	canFallback := len(cfg.CurvePreferences) == 0 &&
		(cfg.MaxVersion == 0 || cfg.MaxVersion >= tls.VersionTLS13)
	if !canFallback {
		tc := tls.Client(raw, cfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = raw.Close()
			return nil, fmt.Errorf("%s: %w", errPrefix, err)
		}
		return tc, nil
	}

	obs := &tlsReadObserver{Conn: raw}
	attemptCtx := ctx
	var (
		probeCancel context.CancelFunc
		probeTimer  *time.Timer
	)
	if budget := mlkemProbeBudget(ctx); budget > 0 {
		attemptCtx, probeCancel = context.WithCancel(ctx)
		probeTimer = time.AfterFunc(budget, func() {
			if obs.state.CompareAndSwap(probeStateWaiting, probeStateTimedOut) {
				probeCancel()
			}
		})
	}

	tc := tls.Client(obs, cfg)
	err = tc.HandshakeContext(attemptCtx)
	if probeTimer != nil {
		probeTimer.Stop()
	}
	// Prevent an already-scheduled probe callback from flipping state to
	// probeStateTimedOut after HandshakeContext has already returned.
	obs.state.CompareAndSwap(probeStateWaiting, probeStateDisarmed)
	if probeCancel != nil {
		probeCancel()
	}
	if err == nil {
		return tc, nil
	}
	_ = raw.Close()

	state := obs.state.Load()
	if !shouldFallbackToClassicTLS(ctx, err, state) {
		if state == probeStateTimedOut && ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, fmt.Errorf("%s: %w", errPrefix, err)
	}

	retryRaw, err := dialRaw(ctx)
	if err != nil {
		return nil, err
	}
	retryCfg := cfg.Clone()
	retryCfg.CurvePreferences = slices.Clone(classicTLSCurves)
	// Omit cached session tickets on the middlebox fallback so an opaque
	// server ticket cannot inflate the single-packet ClientHello.
	retryCfg.ClientSessionCache = nil

	retryTC := tls.Client(retryRaw, retryCfg)
	if err := retryTC.HandshakeContext(ctx); err != nil {
		_ = retryRaw.Close()
		return nil, fmt.Errorf("%s: %w", errPrefix, err)
	}
	return retryTC, nil
}
