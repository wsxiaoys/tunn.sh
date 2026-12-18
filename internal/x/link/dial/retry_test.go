package dial

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"tunn.sh/internal/x/link"
)

// retryScriptTransport is a scripted RelayTransport whose DialRelay callback
// receives the 1-based call count so a test can fail the first attempt with a
// transient error and succeed on the retry.
type retryScriptTransport struct {
	punchErr error
	dialFn   func(call int32) (duplex, error)
	dials    atomic.Int32
}

func (t *retryScriptTransport) StartPunch(context.Context) (link.RelayPunch, error) {
	return &retryScriptPunch{err: t.punchErr}, nil
}

func (t *retryScriptTransport) DialRelay(context.Context) (duplex, error) {
	n := t.dials.Add(1)
	return t.dialFn(n)
}

func (t *retryScriptTransport) Relay(context.Context, link.RelayReq) (link.RelayResp, error) {
	return link.RelayResp{}, errors.New("no peer relay")
}

type retryScriptPunch struct{ err error }

func (p *retryScriptPunch) Exchange(link.PunchReq) (link.PunchResp, error) {
	return link.PunchResp{}, p.err
}

func (p *retryScriptPunch) Close() error { return nil }

// TestColdStartRetriesTransientRelayFailure proves that a transient TCP or DNS
// failure on the initial cold-start relay dial is retried and succeeds once
// the relay recovers.
func TestColdStartRetriesTransientRelayFailure(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		firstErr error
	}{
		{"tcp_conn_refused", errors.New("ssh: connect to host relay port 22: Connection refused")},
		{"dns_temporary", &net.DNSError{Err: "server misbehaving", Name: "tunn.sh", IsTemporary: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := &retryScriptTransport{
				punchErr: errors.New("ssh: dial tcp: i/o timeout"),
				dialFn: func(call int32) (duplex, error) {
					if call == 1 {
						return nil, tc.firstErr
					}
					return eofDuplex{}, nil
				},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, err := Dial(ctx, errSurfaceConfig(t, tr))
			if err != nil {
				t.Fatalf("Dial returned %v; want nil after retrying transient failure", err)
			}
			_ = conn.Close()
			if n := tr.dials.Load(); n != 2 {
				t.Fatalf("DialRelay called %d time(s), want 2", n)
			}
		})
	}
}

// TestColdStartNoRetryOnRelayRefusal proves that a definitive server refusal
// surfaced by the relay (unknown/offline/denied) is never retried and fails
// immediately with the exact server message.
func TestColdStartNoRetryOnRelayRefusal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		code string
		msg  string
	}{
		{link.ErrCodeNotFound, `tunn.sh: unknown node "gpu2"`},
		{link.ErrCodeOffline, `tunn.sh: gpu is offline`},
		{link.ErrCodeDenied, `tunn.sh: permission denied`},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			t.Parallel()
			tr := &errSurfaceTransport{
				punchErr: errors.New("ssh: dial tcp: i/o timeout"),
				dialErr:  link.NewSignalError(tc.code, tc.msg),
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err := Dial(ctx, errSurfaceConfig(t, tr))
			if err == nil {
				t.Fatalf("Run returned nil; want refusal %q", tc.msg)
			}
			if err.Error() != tc.msg {
				t.Fatalf("Run error = %q, want %q", err.Error(), tc.msg)
			}
			if n := tr.dials.Load(); n != 1 {
				t.Fatalf("DialRelay called %d time(s), want 1 (refusal must not retry)", n)
			}
		})
	}
}

// TestColdStartBackoffBudget verifies that an empty non-nil ColdStartBackoff
// disables retries and that a persistently transient failure stops once the
// backoff schedule is exhausted.
func TestColdStartBackoffBudget(t *testing.T) {
	t.Parallel()
	t.Run("disabled", func(t *testing.T) {
		t.Parallel()
		tr := &errSurfaceTransport{
			punchErr: errors.New("ssh: dial tcp: i/o timeout"),
			dialErr:  syscall.ECONNREFUSED,
		}
		cfg := errSurfaceConfig(t, tr)
		cfg.ColdStartBackoff = []time.Duration{}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := Dial(ctx, cfg)
		if !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("Run error = %v, want ECONNREFUSED", err)
		}
		if n := tr.dials.Load(); n != 1 {
			t.Fatalf("DialRelay called %d time(s), want 1 when retries are disabled", n)
		}
	})
	t.Run("exhausted", func(t *testing.T) {
		t.Parallel()
		tr := &errSurfaceTransport{
			punchErr: errors.New("ssh: dial tcp: i/o timeout"),
			dialErr:  syscall.ECONNREFUSED,
		}
		cfg := errSurfaceConfig(t, tr)
		cfg.ColdStartBackoff = []time.Duration{2 * time.Millisecond, 2 * time.Millisecond}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := Dial(ctx, cfg)
		if !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("Run error = %v, want ECONNREFUSED", err)
		}
		if n := tr.dials.Load(); n != 3 {
			t.Fatalf("DialRelay called %d time(s), want 3 (1 initial + 2 retries)", n)
		}
	})
}

// TestTransientDialError pins the conservative classification of cold-start
// errors into retryable transport blips vs non-retryable refusals,
// cancellations, and unknown failures.
func TestTransientDialError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"dns_temporary", &net.DNSError{Err: "server misbehaving", Name: "tunn.sh", IsTemporary: true}, true},
		{"dns_timeout", &net.DNSError{Err: "i/o timeout", Name: "tunn.sh", IsTimeout: true}, true},
		{"dns_permanent", &net.DNSError{Err: "no such host", Name: "tunn.sh", IsNotFound: true}, false},
		{"econnrefused", syscall.ECONNREFUSED, true},
		{"etimedout", syscall.ETIMEDOUT, true},
		{"ehostunreach", syscall.EHOSTUNREACH, true},
		{"enetunreach", syscall.ENETUNREACH, true},
		{"econnreset", syscall.ECONNRESET, true},
		{"ssh_dns_temporary", errors.New("ssh: Could not resolve hostname relay: Temporary failure in name resolution"), true},
		{"ssh_conn_refused", errors.New("ssh: connect to host relay port 22: connection refused"), true},
		{"ssh_op_timed_out", errors.New("ssh: connect to host relay port 22: Operation timed out"), true},
		{"ssh_no_route", errors.New("ssh: connect to host relay port 22: No route to host"), true},
		{"ssh_net_unreach", errors.New("ssh: connect to host relay port 22: Network is unreachable"), true},
		{"ssh_conn_reset", errors.New("kex_exchange_identification: read: Connection reset by peer"), true},
		{"no_path", &noPathError{target: "gpu2.tunn"}, true},
		{"nil", nil, false},
		{"canceled", context.Canceled, false},
		{"deadline_exceeded", context.DeadlineExceeded, false},
		{"refusal_offline", link.NewSignalError(link.ErrCodeOffline, "tunn.sh: gpu is offline"), false},
		{"refusal_not_found", link.NewSignalError(link.ErrCodeNotFound, `tunn.sh: unknown node "gpu2"`), false},
		{"refusal_denied", link.NewSignalError(link.ErrCodeDenied, "tunn.sh: permission denied"), false},
		{"plain_unknown_node", errors.New(`tunn.sh: unknown node "gpu2"`), false},
		{"exit_255", errors.New("exit status 255"), false},
		{"unsupported", errors.New("tunn.sh: unsupported: the node's tunn client is too old for punch streams; update it"), false},
	}
	for _, tc := range cases {
		if got := transientDialError(tc.err); got != tc.want {
			t.Errorf("transientDialError(%s: %v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}
